package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	"github.com/google/uuid"
)

// Which account a consent was for (#130).
//
// A provider profile declares how the broker learns it, in params.identity:
//
//	{"identity": {"source": "id_token"}}
//	    The verified OIDC id_token: external_id from "sub", label from "email"
//	    (both overridable, e.g. Azure: "external_id": "oid", "tenant": "tid").
//	{"identity": {"source": "userinfo", "external_id": "id", "label": "login"}}
//	    GET the profile's user_info_endpoint with the new credential and read the
//	    given fields (dotted paths: "data.id", "bot.owner.user.person.email").
//
// "tenant" names a field folded into the external id ("<tenant>:<id>"), for
// providers whose accounts live inside separate organisations (a Slack team,
// an Azure tenant): one person in two of them is two accounts.
//
// A profile without params.identity declares nothing and the broker learns
// nothing: its consents keep landing on the workspace's default account, as
// they always have.
type identitySpec struct {
	Source     string `json:"source"`
	ExternalID string `json:"external_id"`
	Label      string `json:"label"`
	Tenant     string `json:"tenant"`
}

const (
	identityFromIDToken  = "id_token"
	identityFromUserinfo = "userinfo"
)

// maxIdentityResponse bounds a user-info response the broker reads.
const maxIdentityResponse = 1 << 20

var errNoIdentity = errors.New("identity not available")

// parseIdentitySpec reads params.identity. It returns nil when the profile
// declares none, and an error when the declaration is unusable.
func parseIdentitySpec(params *json.RawMessage) (*identitySpec, error) {
	if params == nil {
		return nil, nil
	}
	var wrapper struct {
		Identity *identitySpec `json:"identity"`
	}
	if err := json.Unmarshal(*params, &wrapper); err != nil || wrapper.Identity == nil {
		return nil, nil
	}
	spec := *wrapper.Identity
	switch spec.Source {
	case identityFromIDToken:
		if spec.ExternalID == "" {
			spec.ExternalID = "sub"
		}
		if spec.Label == "" {
			spec.Label = "email"
		}
	case identityFromUserinfo:
		if spec.ExternalID == "" {
			return nil, fmt.Errorf("identity: source userinfo needs external_id")
		}
	default:
		return nil, fmt.Errorf("identity: unknown source %q", spec.Source)
	}
	return &spec, nil
}

// identityFromClaims picks the account out of a decoded document (id_token
// claims or a user-info response).
func (spec *identitySpec) identityFromClaims(doc map[string]interface{}) (*domain.AccountIdentity, error) {
	id := lookupPath(doc, spec.ExternalID)
	if id == "" {
		return nil, fmt.Errorf("%w: %q missing", errNoIdentity, spec.ExternalID)
	}
	if spec.Tenant != "" {
		tenant := lookupPath(doc, spec.Tenant)
		if tenant == "" {
			return nil, fmt.Errorf("%w: tenant %q missing", errNoIdentity, spec.Tenant)
		}
		id = tenant + ":" + id
	}
	label := ""
	if spec.Label != "" {
		label = lookupPath(doc, spec.Label)
	}
	return &domain.AccountIdentity{ExternalID: id, Label: label}, nil
}

// lookupPath reads a dotted path from a JSON document. Strings are returned as
// they are, numbers in their exact decimal form (a GitHub user id is a number);
// anything else is "".
func lookupPath(doc map[string]interface{}, path string) string {
	var cur interface{} = doc
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = m[part]
	}
	switch v := cur.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func decodeDocument(data []byte) (map[string]interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]interface{}
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// idTokenClaims decodes the claims of an id_token the broker already trusts:
// one it verified at the token exchange, or one it stored after verifying it.
// It does not verify anything itself.
func idTokenClaims(raw string) (map[string]interface{}, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: id_token is not a JWT", errNoIdentity)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: id_token payload: %v", errNoIdentity, err)
	}
	return decodeDocument(payload)
}

// identify learns which account a credential belongs to, as the profile
// declares. idTokenTrusted says whether credentials["id_token"] was verified
// (it is only when "openid" was among the connection's scopes).
func (s *connectionService) identify(ctx context.Context, spec *identitySpec, authType, authHeader, apiBaseURL, userInfoEndpoint string, params *json.RawMessage, credentials map[string]interface{}, idTokenTrusted bool) (*domain.AccountIdentity, error) {
	switch spec.Source {
	case identityFromIDToken:
		raw, _ := credentials["id_token"].(string)
		if raw == "" {
			return nil, fmt.Errorf("%w: no id_token", errNoIdentity)
		}
		if !idTokenTrusted {
			return nil, fmt.Errorf("%w: id_token not verified (openid not requested)", errNoIdentity)
		}
		claims, err := idTokenClaims(raw)
		if err != nil {
			return nil, err
		}
		return spec.identityFromClaims(claims)

	case identityFromUserinfo:
		baseURL := effectiveBaseURL(apiBaseURL, credentials)
		endpoint := renderEndpoint(userInfoEndpoint, credentials)
		if endpoint == "" {
			return nil, fmt.Errorf("%w: profile has no user_info_endpoint", errNoIdentity)
		}
		target := endpoint
		if !(strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://")) {
			if baseURL == "" {
				return nil, fmt.Errorf("%w: relative user_info_endpoint and no api_base_url", errNoIdentity)
			}
			target = strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(endpoint, "/")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errNoIdentity, err)
		}
		req.Header.Set("Accept", "application/json")
		if err := applyAuthStrategy(req, resolveAuthStrategy(authType, authHeader, params), credentials); err != nil {
			return nil, fmt.Errorf("%w: %v", errNoIdentity, err)
		}
		resp, err := s.validationClient().Do(req)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errNoIdentity, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: user-info answered %d", errNoIdentity, resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxIdentityResponse+1))
		if err != nil || len(data) > maxIdentityResponse {
			return nil, fmt.Errorf("%w: user-info response unreadable or too large", errNoIdentity)
		}
		doc, err := decodeDocument(data)
		if err != nil {
			return nil, fmt.Errorf("%w: user-info response is not a JSON object", errNoIdentity)
		}
		return spec.identityFromClaims(doc)
	}
	return nil, errNoIdentity
}

// accountFor works out which account a consent was for, as the provider
// declares (nil when it declares nothing). When it has an identity and the
// workspace still has an unidentified account with the provider (one from
// before identities), it also learns which account that one is, from that
// account's own credential, so a consent for the same account reconnects it
// rather than adding a second one beside it.
//
// It never fails the consent. When the identity can't be learned the consent
// lands as it would with nothing declared (on the default account, superseding
// it), which is what every consent did before; when the unidentified account
// can't be identified the new account is added beside it and nothing is
// superseded, so no working connection is lost on a guess.
func (s *connectionService) accountFor(ctx context.Context, workspaceID string, connID uuid.UUID, providerID uuid.UUID, p *provider.Profile, credentials map[string]interface{}, idTokenTrusted bool) (*domain.AccountIdentity, *domain.IdentifiedAccount) {
	spec, err := parseIdentitySpec(p.Params)
	if err != nil {
		log.Printf("identity: provider %s: %v", p.Name, err)
		return nil, nil
	}
	if spec == nil {
		return nil, nil
	}
	identity, err := s.identify(ctx, spec, p.AuthType, p.AuthHeader, p.APIBaseURL, p.UserInfoEndpoint, p.Params, credentials, idTokenTrusted)
	if err != nil {
		log.Printf("identity: connection %s (provider %s): %v; it lands on the default account", connID, p.Name, err)
		return nil, nil
	}

	unidentified, err := s.connRepo.UnidentifiedAccount(ctx, workspaceID, providerID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("identity: looking up the unidentified account for connection %s: %v", connID, err)
		}
		return identity, nil
	}
	earlierConn, err := s.connRepo.GetWithProvider(ctx, unidentified.ConnectionID)
	if err != nil {
		log.Printf("identity: reading connection %s: %v", unidentified.ConnectionID, err)
		return identity, nil
	}
	earlierCreds, _, err := s.GetToken(ctx, unidentified.ConnectionID)
	if err != nil {
		log.Printf("identity: reading the credential of connection %s: %v", unidentified.ConnectionID, err)
		return identity, nil
	}
	earlierIdentity, err := s.identify(ctx, spec, p.AuthType, p.AuthHeader, p.APIBaseURL, p.UserInfoEndpoint, p.Params,
		earlierCreds, containsScope(earlierConn.Scopes, "openid"))
	if err != nil {
		log.Printf("identity: connection %s, from before identities, could not be identified: %v; the new account is added beside it", unidentified.ConnectionID, err)
		return identity, nil
	}
	return identity, &domain.IdentifiedAccount{AccountID: unidentified.AccountID, ExternalID: earlierIdentity.ExternalID}
}
