package service

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func pkcs1PEM(key *rsa.PrivateKey) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func pkcs8PEM(t *testing.T, key interface{}) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// decodeJWT verifies an RS256 JWT with pub and returns its header and claims.
func decodeJWT(t *testing.T, token string, pub *rsa.PublicKey) (map[string]interface{}, map[string]interface{}) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", token)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("signature encoding: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
	var header, claims map[string]interface{}
	for i, dst := range []*map[string]interface{}{&header, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatal(err)
		}
	}
	return header, claims
}

func TestSignAssertion_RS256WithTheContractClaims(t *testing.T) {
	key := testRSAKey(t)
	now := time.Unix(1_800_000_000, 0)

	token, err := signAssertion(key, "kid-1", assertionClaims{
		Issuer: "svc@example.test", Subject: "ada@example.test", Audience: "https://idp.example.test/token",
		Scopes: []string{"read", "write"},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	header, claims := decodeJWT(t, token, &key.PublicKey)
	if header["alg"] != "RS256" || header["typ"] != "JWT" || header["kid"] != "kid-1" {
		t.Errorf("header = %v", header)
	}
	if claims["iss"] != "svc@example.test" || claims["sub"] != "ada@example.test" ||
		claims["aud"] != "https://idp.example.test/token" || claims["scope"] != "read write" {
		t.Errorf("claims = %v", claims)
	}
	if claims["iat"] != float64(now.Unix()) || claims["exp"] != float64(now.Unix()+300) {
		t.Errorf("iat/exp = %v/%v, want %d/%d", claims["iat"], claims["exp"], now.Unix(), now.Unix()+300)
	}
	jti, _ := claims["jti"].(string)
	if len(jti) < 16 {
		t.Errorf("jti = %q, want a random identifier", jti)
	}
	again, _ := signAssertion(key, "kid-1", assertionClaims{Issuer: "svc@example.test"}, now)
	_, claims2 := decodeJWT(t, again, &key.PublicKey)
	if claims2["jti"] == jti {
		t.Error("two assertions share a jti")
	}
	if _, ok := claims2["sub"]; ok {
		t.Error("an assertion with no subject carries sub")
	}
	if _, ok := claims2["scope"]; ok {
		t.Error("an assertion with no scopes carries scope")
	}
	noKid, _ := signAssertion(key, "", assertionClaims{Issuer: "svc@example.test"}, now)
	if h, _ := decodeJWT(t, noKid, &key.PublicKey); h["kid"] != nil {
		t.Errorf("header without key_id = %v", h)
	}
}

func TestParseJWTBearerCredentials(t *testing.T) {
	key := testRSAKey(t)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	good := func(pemKey string) string {
		b, _ := json.Marshal(map[string]interface{}{
			"issuer": "svc@example.test", "private_key": pemKey, "key_id": "k1",
			"allowed_subject_domains": []string{" Example.TEST ", "example.test", "corp.example"},
		})
		return string(b)
	}

	for name, pemKey := range map[string]string{"pkcs1": pkcs1PEM(key), "pkcs8": pkcs8PEM(t, key)} {
		creds, parsed, err := parseJWTBearerCredentials(json.RawMessage(good(pemKey)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if parsed.N.Cmp(key.N) != 0 {
			t.Errorf("%s: parsed a different key", name)
		}
		if fmt.Sprint(creds.AllowedSubjectDomains) != "[example.test corp.example]" {
			t.Errorf("%s: domains = %v, want lowercased, trimmed, deduplicated", name, creds.AllowedSubjectDomains)
		}
	}

	cases := map[string]struct {
		body string
		code string
	}{
		"not a key":          {good("not a pem"), "invalid_key"},
		"EC key":             {good(pkcs8PEM(t, ecKey)), "invalid_key"},
		"no key":             {`{"issuer":"svc","allowed_subject_domains":["example.test"]}`, "invalid_key"},
		"no issuer":          {`{"private_key":` + mustJSON(pkcs1PEM(key)) + `,"allowed_subject_domains":["example.test"]}`, "issuer_required"},
		"domain with @":      {`{"issuer":"svc","private_key":` + mustJSON(pkcs1PEM(key)) + `,"allowed_subject_domains":["@example.test"]}`, "invalid_subject_domain"},
		"blank domain":       {`{"issuer":"svc","private_key":` + mustJSON(pkcs1PEM(key)) + `,"allowed_subject_domains":["  "]}`, "invalid_subject_domain"},
		"default not in":     {`{"issuer":"svc","private_key":` + mustJSON(pkcs1PEM(key)) + `,"allowed_subject_domains":["example.test"],"subject":"x@other.test"}`, "subject_not_allowed"},
		"credentials absent": {``, "credentials_required"},
	}
	for name, tc := range cases {
		_, _, err := parseJWTBearerCredentials(json.RawMessage(tc.body))
		svcErr, ok := err.(*ServiceError)
		if !ok || svcErr.Code != tc.code || svcErr.HTTPStatus != 400 {
			t.Errorf("%s: got %v, want 400 %s", name, err, tc.code)
		}
		if err != nil && strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("%s: the key leaked into the error: %v", name, err)
		}
	}
}

// A key delegated to no one acts only as itself, or as the one integration
// user its admin configured: no subject a caller names is ever allowed.
func TestParseJWTBearerCredentials_DelegatedToNoOne(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"acting as itself":        `{"issuer":"svc","private_key":` + mustJSON(pkcs1PEM(key)) + `}`,
		"empty domains":           `{"issuer":"svc","private_key":` + mustJSON(pkcs1PEM(key)) + `,"allowed_subject_domains":[]}`,
		"as its integration user": `{"issuer":"svc","private_key":` + mustJSON(pkcs1PEM(key)) + `,"subject":"bot@corp.example"}`,
	} {
		creds, _, err := parseJWTBearerCredentials(json.RawMessage(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(creds.AllowedSubjectDomains) != 0 {
			t.Fatalf("%s: domains %v, want none", name, creds.AllowedSubjectDomains)
		}
		for _, asked := range []string{"bot@corp.example", "ada@corp.example"} {
			if subjectAllowed(asked, creds.AllowedSubjectDomains) {
				t.Fatalf("%s: a caller may name %s", name, asked)
			}
		}
	}
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestSubjectAllowed_ExactDomainOnly(t *testing.T) {
	domains := []string{"example.test"}
	for subject, want := range map[string]bool{
		"ada@example.test":         true,
		"Ada@EXAMPLE.TEST":         true,
		"odd@name@example.test":    true, // the domain is what follows the last @
		"ada@sub.example.test":     false,
		"ada@badexample.test":      false,
		"ada@example.test.evil":    false,
		"ada@example.test@evil.io": false,
		"example.test":             false,
		"@example.test":            false,
		"ada@":                     false,
		"":                         false,
	} {
		if got := subjectAllowed(subject, domains); got != want {
			t.Errorf("subjectAllowed(%q) = %v, want %v", subject, got, want)
		}
	}
}

func TestGrantCache(t *testing.T) {
	c := newGrantCache(3)
	now := time.Now()
	a, b := uuid.New(), uuid.New()
	c.put(a, "sub:x", map[string]interface{}{"access_token": "1"}, now.Add(time.Hour), now.Add(59*time.Minute))
	c.put(a, "sub:y", map[string]interface{}{"access_token": "2"}, now.Add(time.Hour), now.Add(time.Second))
	c.put(b, "sub:x", map[string]interface{}{"access_token": "3"}, now.Add(time.Hour), now.Add(59*time.Minute))

	if tok, exp, ok := c.get(a, "sub:x", now); !ok || tok["access_token"] != "1" || !exp.Equal(now.Add(time.Hour)) {
		t.Errorf("get(a, x) = %v %v %v", tok, exp, ok)
	}
	if _, _, ok := c.get(a, "sub:y", now.Add(2*time.Second)); ok {
		t.Error("an entry past its stale time was served")
	}
	// The returned map is a copy: changing it changes nothing cached.
	tok, _, _ := c.get(b, "sub:x", now)
	tok["access_token"] = "tampered"
	if again, _, _ := c.get(b, "sub:x", now); again["access_token"] != "3" {
		t.Error("the cache handed out its own map")
	}

	// Bounded: the least recently used entry goes first.
	c.put(b, "sub:z", map[string]interface{}{"access_token": "4"}, now.Add(time.Hour), now.Add(59*time.Minute))
	c.put(b, "sub:w", map[string]interface{}{"access_token": "5"}, now.Add(time.Hour), now.Add(59*time.Minute))
	if c.len() > 3 {
		t.Errorf("cache holds %d entries, bound is 3", c.len())
	}

	c.dropConnection(b)
	for _, k := range []string{"sub:x", "sub:z", "sub:w"} {
		if _, _, ok := c.get(b, k, now); ok {
			t.Errorf("entry %s survived dropping its connection", k)
		}
	}

	var nilCache *grantCache
	nilCache.put(a, "k", nil, now, now)
	if _, _, ok := nilCache.get(a, "k", now); ok {
		t.Error("a nil cache served an entry")
	}
	nilCache.dropConnection(a)
}
