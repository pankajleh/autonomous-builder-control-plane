package builderpool

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	_ "crypto/sha1"
	_ "crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
)

// Made-up values: no real account number is ever in the repository.
const (
	testAccount  = "111122223333"
	testRegion   = "ap-south-1"
	testInstance = "i-0123456789abcdef0"
)

// identitySigner is a key and its self-signed certificate, standing in for AWS's.
type identitySigner struct {
	key  *rsa.PrivateKey
	cert []byte
}

func newIdentitySigner(name string) identitySigner {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{Organization: []string{name}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	return identitySigner{key: key, cert: cert}
}

// testSigners are the pinned signer (AWS's stand-in) and another, made once for the package's tests.
var testSigners = sync.OnceValues(func() (identitySigner, identitySigner) {
	return newIdentitySigner("Pinned Test Signer"), newIdentitySigner("Another Signer")
})

func pinnedCheck() *IdentityCheck {
	pinned, _ := testSigners()
	return &IdentityCheck{Key: &pinned.key.PublicKey, AccountID: testAccount, Region: testRegion}
}

// identityContent is an identity document in AWS's shape (its fields, its spacing).
func identityContent(account, region, instance string) []byte {
	return []byte(`{
  "accountId" : "` + account + `",
  "architecture" : "x86_64",
  "availabilityZone" : "` + region + `a",
  "billingProducts" : null,
  "devpayProductCodes" : null,
  "marketplaceProductCodes" : null,
  "imageId" : "ami-0abcdef1234567890",
  "instanceId" : "` + instance + `",
  "instanceType" : "m7i.xlarge",
  "kernelId" : null,
  "pendingTime" : "2026-11-30T08:00:00Z",
  "privateIp" : "127.0.0.1",
  "ramdiskId" : null,
  "region" : "` + region + `",
  "version" : "2017-09-30"
}`)
}

// withPrivateIP answers content with its privateIp line made line ("" leaves the line out).
func withPrivateIP(content []byte, line string) []byte {
	return []byte(strings.Replace(string(content), `  "privateIp" : "127.0.0.1",`+"\n", line, 1))
}

func testDigest(hash crypto.Hash, data []byte) []byte {
	h := hash.New()
	h.Write(data)
	return h.Sum(nil)
}

type documentOptions struct {
	hash          crypto.Hash // SHA-256 when zero
	rsaEncryption bool        // the signature algorithm named rsaEncryption, as OpenSSL does, not sha256WithRSAEncryption
	noAttributes  bool
	contentType   asn1.ObjectIdentifier // the contentType attribute; id-data when nil
	sent          []byte                // the content the document carries, when not the one signed
	certificates  [][]byte              // certificates the document carries
	signers       int                   // signer infos (1 when zero)
	ber           bool                  // AWS's form: indefinite lengths, the content as a constructed OCTET STRING
}

func mustMarshal(t *testing.T, value any, params string) []byte {
	t.Helper()
	data, err := asn1.MarshalWithParams(value, params)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func indefinite(tag byte, parts ...[]byte) []byte {
	out := []byte{tag, 0x80}
	for _, part := range parts {
		out = append(out, part...)
	}
	return append(out, 0, 0)
}

// signDocument makes a PKCS#7 SignedData of content signed by signer, in PEM, as AWS's rsa2048 document is (Stream B's
// asn1parse of ap-south-1's): SHA-256, sha256WithRSAEncryption, the signed attributes contentType, signingTime,
// CMSAlgorithmProtection and messageDigest, and no certificate.
func signDocument(t *testing.T, signer identitySigner, content []byte, o documentOptions) string {
	t.Helper()
	hash := o.hash
	if hash == 0 {
		hash = crypto.SHA256
	}
	digests := map[crypto.Hash]asn1.ObjectIdentifier{crypto.SHA1: {1, 3, 14, 3, 2, 26}, crypto.SHA256: oidSHA256, crypto.SHA512: {2, 16, 840, 1, 101, 3, 4, 2, 3}}
	withRSA := map[crypto.Hash]asn1.ObjectIdentifier{crypto.SHA1: {1, 2, 840, 113549, 1, 1, 5}, crypto.SHA256: oidSHA256WithRSA, crypto.SHA512: {1, 2, 840, 113549, 1, 1, 13}}
	algorithm := pkix.AlgorithmIdentifier{Algorithm: digests[hash], Parameters: asn1.NullRawValue}
	signatureAlgorithm := pkix.AlgorithmIdentifier{Algorithm: withRSA[hash], Parameters: asn1.NullRawValue}
	if o.rsaEncryption {
		signatureAlgorithm.Algorithm = oidRSA
	}
	signedBytes := content
	var attributes asn1.RawValue
	if !o.noAttributes {
		contentType := o.contentType
		if contentType == nil {
			contentType = oidData
		}
		protection := mustMarshal(t, struct {
			Digest    pkix.AlgorithmIdentifier
			Signature pkix.AlgorithmIdentifier `asn1:"tag:1"`
		}{algorithm, signatureAlgorithm}, "")
		set := mustMarshal(t, []pkcs7Attribute{
			{Type: oidContentType, Values: []asn1.RawValue{{FullBytes: mustMarshal(t, contentType, "")}}},
			{Type: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 5}, Values: []asn1.RawValue{{FullBytes: mustMarshal(t, time.Now().UTC(), "")}}},
			{Type: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 52}, Values: []asn1.RawValue{{FullBytes: protection}}},
			{Type: oidMessageDigest, Values: []asn1.RawValue{{FullBytes: mustMarshal(t, testDigest(hash, content), "")}}},
		}, "set")
		signedBytes = set
		attributes = asn1.RawValue{FullBytes: append([]byte{0xa0}, set[1:]...)}
	}
	signature, err := rsa.SignPKCS1v15(rand.Reader, signer.key, hash, testDigest(hash, signedBytes))
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := x509.ParseCertificate(signer.cert)
	issuer := mustMarshal(t, struct {
		Issuer asn1.RawValue
		Serial *big.Int
	}{asn1.RawValue{FullBytes: parsed.RawIssuer}, parsed.SerialNumber}, "")
	info := pkcs7SignerInfo{Version: 1, SignerIdentifier: asn1.RawValue{FullBytes: issuer}, DigestAlgorithm: algorithm, AuthenticatedAttributes: attributes,
		DigestEncryptionAlgorithm: signatureAlgorithm, EncryptedDigest: signature}
	infos := []pkcs7SignerInfo{info}
	for len(infos) < o.signers {
		infos = append(infos, info)
	}
	sent := content
	if o.sent != nil {
		sent = o.sent
	}
	var certificates asn1.RawValue
	if len(o.certificates) > 0 {
		certificates = asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: bytes.Join(o.certificates, nil)}
	}
	explicit := func(inner []byte) asn1.RawValue {
		return asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: inner}
	}
	var der []byte
	if o.ber {
		half := len(sent) / 2
		data := indefinite(0x30, mustMarshal(t, oidData, ""), indefinite(0xa0, indefinite(0x24, mustMarshal(t, sent[:half], ""), mustMarshal(t, sent[half:], ""))))
		var certs []byte
		if len(o.certificates) > 0 {
			certs = mustMarshal(t, certificates, "")
		}
		signedData := indefinite(0x30, mustMarshal(t, 1, ""), mustMarshal(t, []pkix.AlgorithmIdentifier{algorithm}, "set"), data, certs, mustMarshal(t, infos, "set"))
		der = indefinite(0x30, mustMarshal(t, oidSignedData, ""), indefinite(0xa0, signedData))
	} else {
		signedData := mustMarshal(t, pkcs7SignedData{Version: 1, DigestAlgorithms: []pkix.AlgorithmIdentifier{algorithm},
			ContentInfo: pkcs7ContentInfo{ContentType: oidData, Content: explicit(mustMarshal(t, sent, ""))}, Certificates: certificates, SignerInfos: infos}, "")
		der = mustMarshal(t, pkcs7ContentInfo{ContentType: oidSignedData, Content: explicit(signedData)}, "")
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: der}))
}

func identityHello(instance, document string) *builderproto.Hello {
	hello := goodHello(instance)
	hello.IdentityDocument = document
	return hello
}

func TestAnIdentityDocumentSignedByThePinnedKeyChecks(t *testing.T) {
	pinned, _ := testSigners()
	content := identityContent(testAccount, testRegion, testInstance)
	cases := map[string]documentOptions{
		"DER":                                   {},
		"AWS's BER form":                        {ber: true},
		"its signature named rsaEncryption":     {rsaEncryption: true},
		"carrying the pinned certificate (BER)": {certificates: [][]byte{pinned.cert}, ber: true},
	}
	for name, options := range cases {
		document, code, detail := pinnedCheck().Check(identityHello(testInstance, signDocument(t, pinned, content, options)))
		if code != "" {
			t.Errorf("%s: refused %s: %s", name, code, detail)
			continue
		}
		if document.InstanceID != testInstance || document.PrivateIP != "127.0.0.1" || document.PendingTime != "2026-11-30T08:00:00Z" || document.InstanceType != "m7i.xlarge" ||
			document.AvailabilityZone != "ap-south-1a" || document.ImageID != "ami-0abcdef1234567890" {
			t.Errorf("%s: read %+v", name, document)
		}
	}
}

func TestAnIdentityDocumentThatDoesNotCheckIsRefusedAndSaysWhy(t *testing.T) {
	pinned, other := testSigners()
	content := identityContent(testAccount, testRegion, testInstance)
	tampered := identityContent(testAccount, testRegion, "i-0fedcba9876543210")
	large := strings.Repeat(strings.Repeat("A", 64)+"\n", builderproto.MaxIdentityDocumentBytes/64)
	cases := []struct {
		name, document, code, why string
	}{
		{"no document", "", builderproto.CodeIdentityMissing, "--identity-file"},
		// Stream B's finding: a document of another key that carries its own certificate. Only the pinned key counts.
		{"another key with its own certificate", signDocument(t, other, content, documentOptions{certificates: [][]byte{other.cert}}), builderproto.CodeIdentity, "signature"},
		{"another key with its own certificate, BER", signDocument(t, other, content, documentOptions{certificates: [][]byte{other.cert}, ber: true}), builderproto.CodeIdentity, "signature"},
		{"another key carrying the pinned certificate", signDocument(t, other, content, documentOptions{certificates: [][]byte{pinned.cert, other.cert}}), builderproto.CodeIdentity, "signature"},
		{"another key, no signed attributes", signDocument(t, other, content, documentOptions{noAttributes: true, certificates: [][]byte{other.cert}}), builderproto.CodeIdentity, "no signed attributes"},
		{"tampered content", signDocument(t, pinned, content, documentOptions{sent: tampered}), builderproto.CodeIdentity, "messageDigest"},
		{"tampered content, BER", signDocument(t, pinned, content, documentOptions{sent: tampered, ber: true}), builderproto.CodeIdentity, "messageDigest"},
		// AWS signs with SHA-256 and signed attributes: anything else, even of the pinned key, is refused.
		{"no signed attributes", signDocument(t, pinned, content, documentOptions{noAttributes: true}), builderproto.CodeIdentity, "no signed attributes"},
		{"no signed attributes, BER", signDocument(t, pinned, content, documentOptions{noAttributes: true, ber: true}), builderproto.CodeIdentity, "no signed attributes"},
		{"SHA-1", signDocument(t, pinned, content, documentOptions{hash: crypto.SHA1}), builderproto.CodeIdentity, "not SHA-256"},
		{"SHA-512", signDocument(t, pinned, content, documentOptions{hash: crypto.SHA512, ber: true}), builderproto.CodeIdentity, "not SHA-256"},
		{"a signed contentType other than id-data", signDocument(t, pinned, content, documentOptions{contentType: oidSignedData}), builderproto.CodeIdentity, "contentType"},
		{"two signers", signDocument(t, pinned, content, documentOptions{signers: 2}), builderproto.CodeIdentity, "2 signers"},
		{"another account", signDocument(t, pinned, identityContent("999988887777", testRegion, testInstance), documentOptions{}), builderproto.CodeIdentity, `account (ending "7777")`},
		{"another region", signDocument(t, pinned, identityContent(testAccount, "eu-west-1", testInstance), documentOptions{}), builderproto.CodeIdentity, `region "eu-west-1"`},
		{"another instance", signDocument(t, pinned, tampered, documentOptions{}), builderproto.CodeIdentity, `instance "i-0fedcba9876543210"`},
		{"another address", signDocument(t, pinned, withPrivateIP(content, `  "privateIp" : "10.40.0.12",`+"\n"), documentOptions{}), builderproto.CodeIdentity, `another address's: "10.40.0.12"`},
		{"no address", signDocument(t, pinned, withPrivateIP(content, ""), documentOptions{}), builderproto.CodeIdentity, `another address's: ""`},
		{"an address that does not parse", signDocument(t, pinned, withPrivateIP(content, `  "privateIp" : "127.0.0.x",`+"\n"), documentOptions{}), builderproto.CodeIdentity, `another address's: "127.0.0.x"`},
		{"content that is not JSON", signDocument(t, pinned, []byte("not json"), documentOptions{}), builderproto.CodeIdentity, "JSON"},
		{"another PEM type", strings.Replace(signDocument(t, pinned, content, documentOptions{}), "PKCS7", "CERTIFICATE", 2), builderproto.CodeIdentity, "PEM PKCS7"},
		{"not PEM", "MIAGCSqGSIb3DQEHAqCAMIACAQEx", builderproto.CodeIdentity, "PEM PKCS7"},
		{"two PEM blocks", signDocument(t, pinned, content, documentOptions{}) + signDocument(t, pinned, content, documentOptions{}), builderproto.CodeIdentity, "PEM PKCS7"},
		{"a PEM block of no PKCS#7", string(pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: pinned.cert})), builderproto.CodeIdentity, "SignedData"},
		{"a PEM block cut short", string(pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: []byte{0x30, 0x80, 0x06}})), builderproto.CodeIdentity, "BER"},
		{"larger than its limit", "-----BEGIN PKCS7-----\n" + large + "-----END PKCS7-----\n", builderproto.CodeIdentity, "limit"},
	}
	for _, c := range cases {
		_, code, detail := pinnedCheck().Check(identityHello(testInstance, c.document))
		if code != c.code || !strings.Contains(detail, c.why) {
			t.Errorf("%s: %s %q", c.name, code, detail)
		}
		if strings.Contains(detail, testAccount) || strings.Contains(detail, "999988887777") || strings.Contains(detail, "BEGIN") {
			t.Errorf("%s: the detail holds the account or the document: %q", c.name, detail)
		}
	}
	for _, code := range []string{builderproto.CodeIdentity, builderproto.CodeIdentityMissing, builderproto.CodeProtocol, builderproto.CodeVersion} {
		if !builderproto.ResyncFixes[code] || builderproto.ImageFixes[code] {
			t.Fatalf("%s is a re-sync's refusal (exit 3), never a new image's", code)
		}
	}
}

func TestBERBecomesDERAndDERStaysAsItIs(t *testing.T) {
	der := mustMarshal(t, struct {
		A int
		B []byte
		C []asn1.ObjectIdentifier `asn1:"set"`
	}{7, bytes.Repeat([]byte{9}, 300), []asn1.ObjectIdentifier{oidData}}, "")
	if got, rest, err := berToDER(append(append([]byte{}, der...), 0x05, 0x00), 0); err != nil || !bytes.Equal(got, der) || !bytes.Equal(rest, []byte{5, 0}) {
		t.Fatalf("DER came out as %x rest %x: %v", got, rest, err)
	}
	// AWS's form: indefinite lengths, and an OCTET STRING in pieces, one of them itself in pieces.
	ber := indefinite(0x30, []byte{0x02, 0x01, 0x07}, indefinite(0x24, []byte{0x04, 0x02, 'a', 'b'}, indefinite(0x24, []byte{0x04, 0x01, 'c'})))
	want := mustMarshal(t, struct {
		A int
		B []byte
	}{7, []byte("abc")}, "")
	if got, rest, err := berToDER(ber, 0); err != nil || !bytes.Equal(got, want) || len(rest) != 0 {
		t.Fatalf("BER came out as %x: %v", got, err)
	}
	deep := []byte{0x05, 0x00}
	for range maxBERDepth + 2 {
		deep = indefinite(0x30, deep)
	}
	refused := map[string][]byte{
		"empty":                          {},
		"cut short":                      {0x30, 0x05, 0x02, 0x01},
		"no end of contents":             {0x30, 0x80, 0x02, 0x01, 0x07},
		"an indefinite primitive":        {0x04, 0x80, 0x00, 0x00},
		"a length of five bytes":         {0x04, 0x85, 0, 0, 0, 0, 1, 0},
		"an OCTET STRING of an INTEGER":  indefinite(0x24, []byte{0x02, 0x01, 0x07}),
		"nested past its depth":          deep,
		"a long length past its content": {0x04, 0x82, 0xff, 0xff, 0x00},
	}
	for name, data := range refused {
		if _, _, err := berToDER(data, 0); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

// With the identity block, serve refuses a hello without a document (identity_missing) or with one that does not
// check (identity), logs why without the document or the account, and logs a registered instance's own facts.
func TestServeChecksEveryHellosIdentityDocumentWithTheBlock(t *testing.T) {
	pinned, other := testSigners()
	h := start(t, func(c *Config) { c.Pool.Identity = pinnedCheck() })
	content := identityContent(testAccount, testRegion, testInstance)
	refusals := []struct {
		code  string
		hello *builderproto.Hello
	}{
		{builderproto.CodeIdentityMissing, identityHello(testInstance, "")},
		{builderproto.CodeIdentity, identityHello(testInstance, signDocument(t, other, content, documentOptions{certificates: [][]byte{other.cert}, ber: true}))},
		{builderproto.CodeIdentity, identityHello("i-0123456789abcdef1", signDocument(t, pinned, content, documentOptions{ber: true}))},
		{builderproto.CodeIdentity, identityHello(testInstance, signDocument(t, pinned, identityContent("999988887777", testRegion, testInstance), documentOptions{}))},
		{builderproto.CodeIdentity, identityHello(testInstance, signDocument(t, pinned, withPrivateIP(content, `  "privateIp" : "10.40.0.12",`+"\n"), documentOptions{ber: true}))},
	}
	for _, refusal := range refusals {
		b, answer := h.connect(refusal.hello)
		if refused, ok := answer.(*builderproto.Refused); b != nil || !ok || refused.Code != refusal.code {
			t.Fatalf("%s: answer %#v\n%s", refusal.code, answer, h.log)
		}
	}
	// Serve's own facts are not told before the identity checks.
	wrongWall := identityHello(testInstance, "")
	wrongWall.Wall.FileSHA256 = strings.Repeat("0", 64)
	if _, answer := h.connect(wrongWall); answer.(*builderproto.Refused).Code != builderproto.CodeIdentityMissing {
		t.Fatalf("a hello without a document and of another wall: %#v", answer)
	}
	log := h.log.String()
	for _, want := range []string{"reason=identity_missing", `reason=identity detail="the identity document's signature is not the pinned certificate's"`,
		`reason=identity detail="the identity document is instance \"i-0123456789abcdef0\"'s, not hello's"`, `reason=identity detail="the identity document's account (ending \"7777\")`,
		`reason=identity detail="the identity document is another address's: \"10.40.0.12\""`,
		" identity=ap-south-1\n"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in the log:\n%s", want, log)
		}
	}
	document := signDocument(t, pinned, content, documentOptions{ber: true})
	b, answer := h.connect(identityHello(testInstance, document))
	if b == nil {
		t.Fatalf("the instance's own document was refused: %#v\n%s", answer, h.log)
	}
	want := `abcp builder registered instance=i-0123456789abcdef0 slots=2 session=` + b.welcome.SessionID[:8] +
		` pending_time="2026-11-30T08:00:00Z" instance_type="m7i.xlarge" availability_zone="ap-south-1a" image_id="ami-0abcdef1234567890"` + "\n"
	// serve logs the registration after its welcome.
	waitFor(t, func() bool { return strings.Contains(h.log.String(), "abcp builder registered ") })
	if !strings.Contains(h.log.String(), want) {
		t.Fatalf("no %q in the log:\n%s", want, h.log)
	}
	for _, secret := range []string{testAccount, "999988887777", "BEGIN PKCS7", strings.Split(document, "\n")[1]} {
		if strings.Contains(h.log.String(), secret) {
			t.Fatalf("the log holds %q:\n%s", secret, h.log)
		}
	}
}

// Without the block, serve is as before: a document, even one that is not, is not read, and the lines are today's.
func TestWithoutTheIdentityBlockADocumentIsNotRead(t *testing.T) {
	h := start(t, nil)
	b, _ := h.connect(identityHello(testInstance, "not a document"))
	if b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	waitFor(t, func() bool { return strings.Contains(h.log.String(), "abcp builder registered ") })
	if !strings.HasSuffix(h.log.String(), "abcp builder registered instance=i-0123456789abcdef0 slots=2 session="+b.welcome.SessionID[:8]+"\n") ||
		strings.Contains(h.log.String(), "identity") {
		t.Fatalf("log:\n%s", h.log)
	}
}

func writeCertificate(t *testing.T, dir, name string, der []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, mode)
	return path
}

func TestThePoolFilesIdentityBlockLoadsAndRefusesWhatItMustNot(t *testing.T) {
	pinned, _ := testSigners()
	dir := t.TempDir()
	certificate := writeCertificate(t, dir, "aws-identity.pem", pinned.cert, 0o600)
	block := func(edit func(map[string]any)) func(map[string]any) {
		return func(f map[string]any) {
			identity := map[string]any{"certificate_file": certificate, "account_id": testAccount, "region": testRegion}
			if edit != nil {
				edit(identity)
			}
			f["identity"] = identity
		}
	}
	path, _ := writePoolFile(t, block(nil))
	pool, err := Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pool.Identity == nil || !pool.Identity.Key.Equal(&pinned.key.PublicKey) || pool.Identity.AccountID != testAccount || pool.Identity.Region != testRegion {
		t.Fatalf("identity = %+v", pool.Identity)
	}
	// Without the block, or with null, there is no check.
	for _, edit := range []func(map[string]any){nil, func(f map[string]any) { f["identity"] = nil }} {
		path, _ := writePoolFile(t, edit)
		if pool, err := Load(path, nil); err != nil || pool.Identity != nil {
			t.Fatalf("no block: %+v %v", pool.Identity, err)
		}
	}
	_, ed25519Key, _ := ed25519.GenerateKey(rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	ed25519Cert, _ := x509.CreateCertificate(rand.Reader, template, template, ed25519Key.Public(), ed25519Key)
	notPEM := filepath.Join(dir, "not-pem")
	os.WriteFile(notPEM, pinned.cert, 0o600)
	keyPEM := filepath.Join(dir, "key.pem")
	der, _ := x509.MarshalPKCS8PrivateKey(pinned.key)
	os.WriteFile(keyPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	refused := map[string]func(map[string]any){
		"an account of 11 digits": func(i map[string]any) { i["account_id"] = "11112222333" },
		"an account of letters":   func(i map[string]any) { i["account_id"] = "1111222233aa" },
		"no account":              func(i map[string]any) { delete(i, "account_id") },
		"a region without number": func(i map[string]any) { i["region"] = "ap-south" },
		"an uppercase region":     func(i map[string]any) { i["region"] = "AP-SOUTH-1" },
		"a region of one part":    func(i map[string]any) { i["region"] = "apsouth-1" },
		"no region":               func(i map[string]any) { delete(i, "region") },
		"no certificate":          func(i map[string]any) { i["certificate_file"] = filepath.Join(dir, "missing.pem") },
		"a relative certificate":  func(i map[string]any) { i["certificate_file"] = "aws-identity.pem" },
		"a certificate others read": func(i map[string]any) {
			i["certificate_file"] = writeCertificate(t, dir, "open.pem", pinned.cert, 0o644)
		},
		"a certificate not in PEM": func(i map[string]any) { i["certificate_file"] = notPEM },
		"a key, not a certificate": func(i map[string]any) { i["certificate_file"] = keyPEM },
		"an Ed25519 certificate": func(i map[string]any) {
			i["certificate_file"] = writeCertificate(t, dir, "ed25519.pem", ed25519Cert, 0o600)
		},
		"an unknown field": func(i map[string]any) { i["image_id"] = "ami-0abcdef1234567890" },
	}
	for name, edit := range refused {
		path, _ := writePoolFile(t, block(edit))
		if _, err := Load(path, nil); err == nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), testAccount) {
			t.Errorf("%s: the error names the account: %v", name, err)
		}
	}
	notABlock, _ := writePoolFile(t, func(f map[string]any) { f["identity"] = "on" })
	if _, err := Load(notABlock, nil); err == nil {
		t.Fatal("an identity that is not a block was accepted")
	}
}
