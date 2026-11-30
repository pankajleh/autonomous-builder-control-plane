package builderpool

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/enginelane"
)

// The instance's signed identity document (docs/plans/builder-pool-protocol.md §14). With the pool file's identity
// block, every hello carries AWS's rsa2048 document of its instance: a PKCS#7 SignedData, in PEM, with the JSON
// document as its content. serve checks it offline, with the certificate the pool file pins and nothing else: a
// certificate the document carries is never read, so a document signed by any other key, with its own certificate in
// it, is refused (`openssl smime -verify -noverify` takes one, Stream B found).

// IdentityV1 is the pool file's identity block: AWS's certificate for the region's rsa2048 documents (PEM X.509, a
// protected file read like tls_key_file), and the account and region every builder's document must name.
type IdentityV1 struct {
	CertificateFile string `json:"certificate_file"`
	AccountID       string `json:"account_id"`
	Region          string `json:"region"`
}

// IdentityCheck is a loaded identity block: the pinned certificate's RSA key, and the account and region.
type IdentityCheck struct {
	Key       *rsa.PublicKey
	AccountID string
	Region    string
}

// InstanceIdentity is what serve reads of a document that checked: the fields it compares and those it logs.
type InstanceIdentity struct {
	AccountID        string `json:"accountId"`
	Region           string `json:"region"`
	InstanceID       string `json:"instanceId"`
	PrivateIP        string `json:"privateIp"`
	PendingTime      string `json:"pendingTime"`
	InstanceType     string `json:"instanceType"`
	AvailabilityZone string `json:"availabilityZone"`
	ImageID          string `json:"imageId"`
}

const maxCertificateFileBytes = 16 << 10

var (
	accountPattern = regexp.MustCompile(`^[0-9]{12}$`)
	regionPattern  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
)

// loadIdentity checks the pool file's identity block and reads its certificate.
func loadIdentity(block IdentityV1) (*IdentityCheck, error) {
	if !accountPattern.MatchString(block.AccountID) {
		return nil, errors.New("identity's account_id must be 12 digits")
	}
	if !regionPattern.MatchString(block.Region) {
		return nil, errors.New("identity's region must be an AWS region's name, as ap-south-1")
	}
	if !filepath.IsAbs(block.CertificateFile) || filepath.Clean(block.CertificateFile) != block.CertificateFile {
		return nil, errors.New("identity's certificate_file must be an absolute clean path")
	}
	data, err := enginelane.ReadPrivate(block.CertificateFile, maxCertificateFileBytes)
	if err != nil {
		return nil, fmt.Errorf("identity's certificate_file: %v", err)
	}
	pemBlock, _ := pem.Decode(data)
	if pemBlock == nil || pemBlock.Type != "CERTIFICATE" {
		return nil, errors.New("identity's certificate_file is not a PEM certificate")
	}
	certificate, err := x509.ParseCertificate(pemBlock.Bytes)
	if err != nil {
		return nil, errors.New("identity's certificate_file does not parse as an X.509 certificate")
	}
	key, ok := certificate.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("identity's certificate_file must hold an RSA key (AWS's rsa2048 certificate)")
	}
	return &IdentityCheck{Key: key, AccountID: block.AccountID, Region: block.Region}, nil
}

// Check checks hello's identity document: its signature by the pinned key, then its account, region, instance and
// address. It answers the refusal's code and why (never the document, and the account by its last four digits only).
func (c *IdentityCheck) Check(hello *builderproto.Hello) (InstanceIdentity, string, string) {
	if hello.IdentityDocument == "" {
		return InstanceIdentity{}, builderproto.CodeIdentityMissing, "the pool requires the instance's signed identity document (abcp builder --identity-file)"
	}
	content, err := c.verify(hello.IdentityDocument)
	if err != nil {
		return InstanceIdentity{}, builderproto.CodeIdentity, err.Error()
	}
	var document InstanceIdentity
	// AWS's format: fields serve does not read are AWS's, and accepted.
	if err := json.Unmarshal(content, &document); err != nil {
		return InstanceIdentity{}, builderproto.CodeIdentity, "the identity document's content is not AWS's JSON document"
	}
	if document.AccountID != c.AccountID {
		return InstanceIdentity{}, builderproto.CodeIdentity, fmt.Sprintf("the identity document's account (ending %q) is not the pool file's", lastFour(document.AccountID))
	}
	if document.Region != c.Region {
		return InstanceIdentity{}, builderproto.CodeIdentity, fmt.Sprintf("the identity document's region %q is not the pool file's %q", bounded(document.Region, 64), c.Region)
	}
	if document.InstanceID != hello.InstanceID {
		return InstanceIdentity{}, builderproto.CodeIdentity, fmt.Sprintf("the identity document is instance %q's, not hello's", bounded(document.InstanceID, 64))
	}
	// hello's private_ip is the connection's address already (checkHello): the document binds the instance to it.
	if address := net.ParseIP(document.PrivateIP); address == nil || !address.Equal(net.ParseIP(hello.PrivateIP)) {
		return InstanceIdentity{}, builderproto.CodeIdentity, fmt.Sprintf("the identity document is another address's: %q", bounded(document.PrivateIP, 64))
	}
	return document, "", ""
}

func lastFour(value string) string {
	if len(value) > 4 {
		return value[len(value)-4:]
	}
	return value
}

// The PKCS#7 (RFC 2315) structures serve reads; a signer's identifier and the certificates are never read.
type pkcs7ContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"explicit,optional,tag:0"`
}

type pkcs7SignedData struct {
	Version          int
	DigestAlgorithms []pkix.AlgorithmIdentifier `asn1:"set"`
	ContentInfo      pkcs7ContentInfo
	Certificates     asn1.RawValue     `asn1:"optional,tag:0"`
	CRLs             asn1.RawValue     `asn1:"optional,tag:1"`
	SignerInfos      []pkcs7SignerInfo `asn1:"set"`
}

type pkcs7SignerInfo struct {
	Version                   int
	SignerIdentifier          asn1.RawValue
	DigestAlgorithm           pkix.AlgorithmIdentifier
	AuthenticatedAttributes   asn1.RawValue `asn1:"optional,tag:0"`
	DigestEncryptionAlgorithm pkix.AlgorithmIdentifier
	EncryptedDigest           []byte
	UnauthenticatedAttributes asn1.RawValue `asn1:"optional,tag:1"`
}

type pkcs7Attribute struct {
	Type   asn1.ObjectIdentifier
	Values []asn1.RawValue `asn1:"set"`
}

var (
	oidData          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidSignedData    = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	oidContentType   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 3}
	oidMessageDigest = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 4}
	oidRSA           = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}
)

// What AWS's rsa2048 documents use (Stream B's asn1parse of ap-south-1's): SHA-256, and RSA PKCS#1 v1.5, named
// sha256WithRSAEncryption (rsaEncryption, as OpenSSL names it, is taken too).
var (
	oidSHA256        = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	oidSHA256WithRSA = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}
)

var errAttributesDoNotParse = errors.New("the identity document's signed attributes do not parse")

func sha256Of(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// verify answers the document's content once its one signer's signature checks with the pinned key: over its signed
// attributes as a SET, once their messageDigest is the content's digest and their contentType is id-data. AWS's
// documents always carry them; one without is refused.
func (c *IdentityCheck) verify(document string) ([]byte, error) {
	if len(document) > builderproto.MaxIdentityDocumentBytes {
		return nil, errors.New("the identity document is larger than its limit")
	}
	block, rest := pem.Decode([]byte(document))
	if block == nil || block.Type != "PKCS7" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("the identity document is not one PEM PKCS7 block")
	}
	der, after, err := berToDER(block.Bytes, 0)
	if err != nil || len(after) != 0 {
		return nil, errors.New("the identity document is not one BER element")
	}
	var info pkcs7ContentInfo
	if rest, err := asn1.Unmarshal(der, &info); err != nil || len(rest) != 0 || !info.ContentType.Equal(oidSignedData) || len(info.Content.Bytes) == 0 {
		return nil, errors.New("the identity document is not a PKCS#7 SignedData")
	}
	var signed pkcs7SignedData
	if rest, err := asn1.Unmarshal(info.Content.Bytes, &signed); err != nil || len(rest) != 0 {
		return nil, errors.New("the identity document's SignedData does not parse")
	}
	var content []byte
	if !signed.ContentInfo.ContentType.Equal(oidData) || len(signed.ContentInfo.Content.Bytes) == 0 {
		return nil, errors.New("the identity document carries no data content")
	}
	if rest, err := asn1.Unmarshal(signed.ContentInfo.Content.Bytes, &content); err != nil || len(rest) != 0 {
		return nil, errors.New("the identity document's content is not an OCTET STRING")
	}
	if len(signed.SignerInfos) != 1 {
		return nil, fmt.Errorf("the identity document has %d signers, not one", len(signed.SignerInfos))
	}
	signer := signed.SignerInfos[0]
	if !signer.DigestAlgorithm.Algorithm.Equal(oidSHA256) {
		return nil, errors.New("the identity document's digest is not SHA-256")
	}
	if algorithm := signer.DigestEncryptionAlgorithm.Algorithm; !algorithm.Equal(oidSHA256WithRSA) && !algorithm.Equal(oidRSA) {
		return nil, errors.New("the identity document's signature is not RSA PKCS#1 v1.5 with SHA-256")
	}
	attributes := signer.AuthenticatedAttributes
	if len(attributes.FullBytes) == 0 {
		return nil, errors.New("the identity document has no signed attributes")
	}
	if !attributes.IsCompound || attributes.FullBytes[0] != 0xa0 {
		return nil, errAttributesDoNotParse
	}
	digest, contentType, err := readSignedAttributes(attributes.Bytes)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(digest, sha256Of(content)) != 1 {
		return nil, errors.New("the identity document's content is not what its signer signed (messageDigest)")
	}
	if !contentType.Equal(oidData) {
		return nil, errors.New("the identity document's signed contentType is not id-data")
	}
	// The signature is over the attributes' DER as a SET OF, not under their [0] IMPLICIT tag.
	signedBytes := append([]byte{0x31}, attributes.FullBytes[1:]...)
	if err := rsa.VerifyPKCS1v15(c.Key, crypto.SHA256, sha256Of(signedBytes), signer.EncryptedDigest); err != nil {
		return nil, errors.New("the identity document's signature is not the pinned certificate's")
	}
	return content, nil
}

// readSignedAttributes answers the messageDigest and contentType attributes, each required once with one value. Any
// other attribute (AWS's signingTime and CMSAlgorithmProtection) is signed with them and not read.
func readSignedAttributes(data []byte) ([]byte, asn1.ObjectIdentifier, error) {
	var digest []byte
	var contentType asn1.ObjectIdentifier
	seen := map[string]bool{}
	for len(data) > 0 {
		var attribute pkcs7Attribute
		rest, err := asn1.Unmarshal(data, &attribute)
		if err != nil {
			return nil, nil, errAttributesDoNotParse
		}
		data = rest
		kind := attribute.Type.String()
		if !attribute.Type.Equal(oidMessageDigest) && !attribute.Type.Equal(oidContentType) {
			continue
		}
		if seen[kind] || len(attribute.Values) != 1 {
			return nil, nil, errors.New("the identity document names its messageDigest or contentType twice")
		}
		seen[kind] = true
		value := attribute.Values[0].FullBytes
		if attribute.Type.Equal(oidMessageDigest) {
			if rest, err := asn1.Unmarshal(value, &digest); err != nil || len(rest) != 0 {
				return nil, nil, errors.New("the identity document's messageDigest is not an OCTET STRING")
			}
		} else if rest, err := asn1.Unmarshal(value, &contentType); err != nil || len(rest) != 0 {
			return nil, nil, errors.New("the identity document's contentType is not an OID")
		}
	}
	if digest == nil || contentType == nil {
		return nil, nil, errors.New("the identity document's signed attributes lack messageDigest or contentType")
	}
	return digest, contentType, nil
}

// maxBERDepth bounds a document's nesting.
const maxBERDepth = 32

// berToDER re-encodes data's first element in DER for encoding/asn1, and answers what follows it. AWS writes its
// documents in BER: indefinite lengths, and the content as a constructed OCTET STRING of pieces. Those become definite
// lengths and one primitive OCTET STRING of the pieces' bytes; an element already in DER comes out byte for byte, so
// the signed attributes keep the bytes they were signed as.
func berToDER(data []byte, depth int) ([]byte, []byte, error) {
	if depth > maxBERDepth {
		return nil, nil, errors.New("nested too deep")
	}
	tagEnd := 1
	if len(data) > 0 && data[0]&0x1f == 0x1f {
		// The high tag number form: the tag's bytes go on while their top bit is set.
		for tagEnd < len(data) && data[tagEnd]&0x80 != 0 {
			tagEnd++
		}
		tagEnd++
	}
	if len(data) < tagEnd+1 {
		return nil, nil, errors.New("cut short")
	}
	tag, constructed, body := data[:tagEnd], data[0]&0x20 != 0, data[tagEnd+1:]
	var pieces [][]byte
	var contents, rest []byte
	if lengthByte := data[tagEnd]; lengthByte == 0x80 {
		if !constructed {
			return nil, nil, errors.New("an indefinite length on a primitive element")
		}
		for {
			if len(body) >= 2 && body[0] == 0 && body[1] == 0 {
				rest = body[2:]
				break
			}
			piece, after, err := berToDER(body, depth+1)
			if err != nil {
				return nil, nil, err
			}
			pieces, body = append(pieces, piece), after
		}
	} else {
		length, size := int(lengthByte), 0
		if lengthByte > 0x80 {
			size, length = int(lengthByte&0x7f), 0
			if size > 4 || len(body) < size {
				return nil, nil, errors.New("a length past its limit")
			}
			for _, b := range body[:size] {
				length = length<<8 | int(b)
			}
		}
		if length < 0 || length > len(body)-size {
			return nil, nil, errors.New("cut short")
		}
		contents, rest = body[size:size+length], body[size+length:]
		for inner := contents; constructed && len(inner) > 0; {
			piece, after, err := berToDER(inner, depth+1)
			if err != nil {
				return nil, nil, err
			}
			pieces, inner = append(pieces, piece), after
		}
	}
	if constructed && len(tag) == 1 && tag[0] == 0x24 {
		// A constructed OCTET STRING: one primitive string of its pieces' bytes.
		var value []byte
		for _, piece := range pieces {
			var octets []byte
			if after, err := asn1.Unmarshal(piece, &octets); err != nil || len(after) != 0 {
				return nil, nil, errors.New("a constructed OCTET STRING of something else")
			}
			value = append(value, octets...)
		}
		return appendElement([]byte{0x04}, value), rest, nil
	}
	if constructed {
		contents = nil
		for _, piece := range pieces {
			contents = append(contents, piece...)
		}
	}
	return appendElement(append([]byte{}, tag...), contents), rest, nil
}

// appendElement appends contents' DER length and contents to tag.
func appendElement(tag, contents []byte) []byte {
	n := len(contents)
	switch {
	case n < 0x80:
		tag = append(tag, byte(n))
	default:
		var size []byte
		for ; n > 0; n >>= 8 {
			size = append([]byte{byte(n)}, size...)
		}
		tag = append(append(tag, 0x80|byte(len(size))), size...)
	}
	return append(tag, contents...)
}
