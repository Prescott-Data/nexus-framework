package service

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	tokenvault "github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
)

// Grants that act as a subject: jwt_bearer (RFC 7523 §2.1), where the broker
// signs an assertion naming the person to act as under a trust an
// administrator granted the issuer (domain-wide delegation, a JWT bearer
// flow), and token_exchange (RFC 8693), where a caller's token is exchanged.

const (
	grantTypeJWTBearer     = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	grantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	tokenTypeJWT           = "urn:ietf:params:oauth:token-type:jwt"
	tokenTypeAccessToken   = "urn:ietf:params:oauth:token-type:access_token"
	// assertionLifetime is how long a signed assertion is valid (exp - iat).
	assertionLifetime = 300 * time.Second
)

// jwtBearerCredentials is what a jwt_bearer connection stores, encrypted, in
// place of a token: who signs, with which key, and whom it may act as.
type jwtBearerCredentials struct {
	Issuer                string   `json:"issuer"`
	PrivateKey            string   `json:"private_key"`
	KeyID                 string   `json:"key_id,omitempty"`
	AllowedSubjectDomains []string `json:"allowed_subject_domains"`
	// Subject is the default subject (the integration user the connection
	// acts as when no subject is named). Empty: the issuer acts as itself.
	Subject string `json:"subject,omitempty"`
}

// parseJWTBearerCredentials validates the credentials of a jwt_bearer
// connection: an issuer, an RSA private key in PEM (PKCS#1 or PKCS#8), and at
// least one allowed subject domain, lowercased. A default subject must be in
// an allowed domain. Errors never repeat the key.
func parseJWTBearerCredentials(raw json.RawMessage) (*jwtBearerCredentials, *rsa.PrivateKey, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil, ErrBadRequest("credentials_required", "jwt_bearer connections need credentials: issuer, private_key, allowed_subject_domains")
	}
	var c jwtBearerCredentials
	if err := json.Unmarshal(trimmed, &c); err != nil {
		return nil, nil, ErrBadRequest("invalid_credentials", "credentials must be a JSON object with issuer, private_key, key_id, allowed_subject_domains, subject")
	}
	c.Issuer = strings.TrimSpace(c.Issuer)
	c.KeyID = strings.TrimSpace(c.KeyID)
	c.Subject = strings.TrimSpace(c.Subject)
	if c.Issuer == "" {
		return nil, nil, ErrBadRequest("issuer_required", "credentials.issuer is required")
	}
	key, err := parseRSAPrivateKey(c.PrivateKey)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	domains := make([]string, 0, len(c.AllowedSubjectDomains))
	for _, d := range c.AllowedSubjectDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || strings.ContainsAny(d, "@ \t\r\n") {
			return nil, nil, ErrBadRequest("invalid_subject_domain", "credentials.allowed_subject_domains entries must be domain names, such as example.com")
		}
		if !seen[d] {
			seen[d] = true
			domains = append(domains, d)
		}
	}
	// No domains: the key is delegated to no one. It acts as itself, or as
	// the integration user its admin configured (subject), and every subject
	// a caller names is refused.
	c.AllowedSubjectDomains = domains
	if c.Subject != "" && len(domains) > 0 && !subjectAllowed(c.Subject, domains) {
		return nil, nil, ErrBadRequest("subject_not_allowed", "credentials.subject is not in an allowed subject domain")
	}
	return &c, key, nil
}

func parseRSAPrivateKey(pemKey string) (*rsa.PrivateKey, error) {
	invalid := ErrBadRequest("invalid_key", "credentials.private_key must be an RSA private key in PEM (PKCS#1 or PKCS#8)")
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemKey)))
	if block == nil {
		return nil, invalid
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, invalid
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, invalid
	}
	return key, nil
}

// subjectAllowed reports whether subject is an email address whose domain
// (the text after the last @, lowercased) is exactly one of domains. No
// subdomain or suffix matching: sub.example.com is not example.com.
func subjectAllowed(subject string, domains []string) bool {
	at := strings.LastIndex(subject, "@")
	if at <= 0 || at == len(subject)-1 {
		return false
	}
	domain := strings.ToLower(subject[at+1:])
	for _, d := range domains {
		if d == domain {
			return true
		}
	}
	return false
}

// assertionClaims are the claims of a JWT bearer assertion.
type assertionClaims struct {
	Issuer   string
	Subject  string // omitted when empty: the issuer acts as itself
	Audience string
	Scopes   []string
}

// signAssertion signs an RS256 JWT bearer assertion: iss, sub (when there is
// one), aud, scope (space-joined, when there are scopes), iat, exp = iat+300
// and a random jti; header kid when keyID is set.
func signAssertion(key *rsa.PrivateKey, keyID string, c assertionClaims, now time.Time) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if keyID != "" {
		header["kid"] = keyID
	}
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	claims := map[string]interface{}{
		"iss": c.Issuer,
		"aud": c.Audience,
		"iat": now.Unix(),
		"exp": now.Add(assertionLifetime).Unix(),
		"jti": hex.EncodeToString(jti),
	}
	if c.Subject != "" {
		claims["sub"] = c.Subject
	}
	if len(c.Scopes) > 0 {
		claims["scope"] = strings.Join(c.Scopes, " ")
	}
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// jwtBearerGrant signs an assertion for subject and makes the grant. The
// client authenticates only when the profile has a client secret.
func (s *connectionService) jwtBearerGrant(ctx context.Context, client grantClient, creds *jwtBearerCredentials, key *rsa.PrivateKey, subject string, scopes []string) (map[string]interface{}, error) {
	audience := client.params.Audience
	if audience == "" {
		audience = client.tokenURL
	}
	assertion, err := signAssertion(key, creds.KeyID, assertionClaims{
		Issuer: creds.Issuer, Subject: subject, Audience: audience, Scopes: scopes,
	}, time.Now())
	if err != nil {
		return nil, ErrInternalWithErr(err, "assertion_failed", "Failed to sign the assertion")
	}
	form := url.Values{}
	form.Set("grant_type", grantTypeJWTBearer)
	form.Set("assertion", assertion)
	return s.requestGrant(ctx, client, form, clientAuth{})
}

// cacheGrant keeps a minted token for (connection, key) until its expiry
// less the skew.
func (s *connectionService) cacheGrant(conn domain.ConnectionWithProvider, key string, tokens map[string]interface{}, expiresAt time.Time) {
	s.grants.put(conn.ID, key, tokens, expiresAt, expiresAt.Add(-grantExpirySkew))
}

func subjectCacheKey(subject string) string { return "sub:" + subject }

// loadJWTBearerCredentials reads a jwt_bearer connection's stored credentials.
func (s *connectionService) loadJWTBearerCredentials(ctx context.Context, conn *domain.ConnectionWithProvider) (*jwtBearerCredentials, *rsa.PrivateKey, error) {
	token, err := s.tokenRepo.Get(ctx, conn.ID)
	if err != nil {
		return nil, nil, ErrNotFoundWithErr(err, "token_not_found", "Connection credentials not found")
	}
	plaintext, err := tokenvault.Decrypt(s.encryptionKey, token.EncryptedData)
	if err != nil {
		return nil, nil, ErrInternalWithErr(err, "decrypt_failed", "Failed to decrypt the connection credentials")
	}
	creds, key, err := parseJWTBearerCredentials(plaintext)
	if err != nil {
		// Stored credentials were validated on the way in; failing now means
		// the row is damaged, not that the caller asked wrongly.
		return nil, nil, ErrInternal("invalid_stored_credentials", "The connection's stored credentials are unusable; create the connection again")
	}
	return creds, key, nil
}

// mintJWTBearer hands out a token acting as subject (which must be in an
// allowed domain), or, with none, as the default subject, or as the issuer
// itself when there is no default.
func (s *connectionService) mintJWTBearer(ctx context.Context, conn *domain.ConnectionWithProvider, subject string) (*TokenGrant, error) {
	creds, key, err := s.loadJWTBearerCredentials(ctx, conn)
	if err != nil {
		return nil, err
	}
	if subject != "" {
		if !subjectAllowed(subject, creds.AllowedSubjectDomains) {
			return nil, ErrForbidden("subject_not_allowed", "The subject is not in a domain this connection may act for")
		}
	} else {
		subject = creds.Subject
	}
	grant := &TokenGrant{ProviderName: conn.ProviderName, AuthType: provider.AuthTypeJWTBearer, Subject: subject}

	cacheKey := subjectCacheKey(subject)
	if tokens, expiresAt, ok := s.grants.get(conn.ID, cacheKey, time.Now()); ok {
		grant.Response = grantTokenResponse(conn, tokens, expiresAt)
		return grant, nil
	}
	_, client, err := s.grantClientFor(ctx, conn.ProviderID, conn.WorkspaceID)
	if err != nil {
		return nil, err
	}
	tokens, err := s.jwtBearerGrant(ctx, client, creds, key, subject, conn.Scopes)
	if err != nil {
		return nil, err
	}
	expiresAt := grantExpiry(tokens, time.Now())
	s.cacheGrant(*conn, cacheKey, tokens, expiresAt)
	grant.Response = grantTokenResponse(conn, tokens, expiresAt)
	return grant, nil
}

// mintTokenExchange exchanges the caller's subject token (RFC 8693). Tokens
// are cached per hash of the subject token and its type; the subject token
// itself is never kept.
func (s *connectionService) mintTokenExchange(ctx context.Context, conn *domain.ConnectionWithProvider, req MintTokenRequest) (*TokenGrant, error) {
	params := readGrantParams(conn.ProviderParams)
	tokenType := strings.TrimSpace(req.SubjectTokenType)
	if tokenType == "" {
		tokenType = params.SubjectTokenType
	}
	if tokenType == "" {
		tokenType = tokenTypeJWT
	}
	digest := sha256.Sum256([]byte(req.SubjectToken))
	cacheKey := "ste:" + tokenType + ":" + hex.EncodeToString(digest[:])
	grant := &TokenGrant{ProviderName: conn.ProviderName, AuthType: provider.AuthTypeTokenExchange}

	if tokens, expiresAt, ok := s.grants.get(conn.ID, cacheKey, time.Now()); ok {
		grant.Response = grantTokenResponse(conn, tokens, expiresAt)
		return grant, nil
	}
	_, client, err := s.grantClientFor(ctx, conn.ProviderID, conn.WorkspaceID)
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", grantTypeTokenExchange)
	form.Set("subject_token", req.SubjectToken)
	form.Set("subject_token_type", tokenType)
	form.Set("requested_token_type", tokenTypeAccessToken)
	if len(conn.Scopes) > 0 {
		form.Set("scope", strings.Join(conn.Scopes, " "))
	}
	if client.params.Audience != "" {
		form.Set("audience", client.params.Audience)
	}
	if client.params.Resource != "" {
		form.Set("resource", client.params.Resource)
	}
	tokens, err := s.requestGrant(ctx, client, form, clientAuth{idWithoutSecret: true})
	if err != nil {
		return nil, err
	}
	expiresAt := grantExpiry(tokens, time.Now())
	s.cacheGrant(*conn, cacheKey, tokens, expiresAt)
	grant.Response = grantTokenResponse(conn, tokens, expiresAt)
	return grant, nil
}

func subjectTokenRequired() *ServiceError {
	return NewServiceError(http.StatusBadRequest, nil, "subject_token_required",
		"This connection exchanges a caller's token: POST /connections/{id}/token with subject_token")
}
