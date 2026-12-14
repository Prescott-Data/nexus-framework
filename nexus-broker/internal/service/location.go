package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
)

// Where a connection's account lives.
//
// Some providers serve every account at one address. Others serve each account
// at its own: a Salesforce org at its instance host, a QuickBooks company under
// its realm id, an Atlassian site under its cloud id, a Xero organisation named
// by a tenant header. The profile's api_base_url is then a template over facts
// the broker learns at sign-in, e.g. "{instance_url}/services/data/v59.0" or
// "https://quickbooks.api.intuit.com/v3/company/{realmId}".
//
// A fact the token response carries (Salesforce's instance_url) is already in
// the credential and needs no declaration. Others are declared in
// params.location, keyed by the field the credential records them under:
//
//	{"location": {
//	    "realmId": {"from": "callback"},
//	        the redirect back from the provider names it (query parameter
//	        "param", default the field name)
//	    "cloudId": {"from": "lookup", "url": "https://api.atlassian.com/oauth/token/accessible-resources", "path": "id"}
//	        one GET with the new credential; the answer is the account itself,
//	        or a list of the accounts the credential reaches, of which there
//	        must be exactly one; "path" is the dotted field within it
//	}}
//
// A fact that cannot be learned is left out, never guessed: with several sites
// to choose from, the broker does not pick one. A connection whose address
// template has an unfilled placeholder needs attention and gives no token (see
// GetToken), so the caller is told to reconnect instead of being handed a
// half-filled URL.
type locationFact struct {
	From  string `json:"from"`
	Param string `json:"param"`
	URL   string `json:"url"`
	Path  string `json:"path"`
}

const (
	locationFromCallback = "callback"
	locationFromLookup   = "lookup"
)

// parseLocationSpec reads params.location: nil when the profile declares none.
func parseLocationSpec(params *json.RawMessage) (map[string]locationFact, error) {
	if params == nil {
		return nil, nil
	}
	var wrapper struct {
		Location map[string]locationFact `json:"location"`
	}
	if err := json.Unmarshal(*params, &wrapper); err != nil {
		return nil, nil
	}
	for field, fact := range wrapper.Location {
		switch fact.From {
		case locationFromCallback:
		case locationFromLookup:
			if fact.URL == "" || fact.Path == "" {
				return nil, fmt.Errorf("location %q: a lookup needs url and path", field)
			}
		default:
			return nil, fmt.Errorf("location %q: unknown source %q", field, fact.From)
		}
	}
	return wrapper.Location, nil
}

// learnLocation records, in credentials, the location facts the profile
// declares. It never fails the consent: a fact it cannot learn is left out and
// logged, and the connection then has no address until it is reconnected.
// A fact never replaces a field the token response already set.
func (s *connectionService) learnLocation(ctx context.Context, p *provider.Profile, credentials map[string]interface{}, callback url.Values) {
	spec, err := parseLocationSpec(p.Params)
	if err != nil {
		log.Printf("location: provider %s: %v", p.Name, err)
		return
	}
	fields := make([]string, 0, len(spec))
	for field := range spec {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		if _, set := credentials[field]; set {
			continue
		}
		fact := spec[field]
		var value string
		switch fact.From {
		case locationFromCallback:
			param := fact.Param
			if param == "" {
				param = field
			}
			value = strings.TrimSpace(callback.Get(param))
		case locationFromLookup:
			value, err = s.lookupLocation(ctx, p, fact, credentials)
			if err != nil {
				log.Printf("location: provider %s: %s not learned: %v", p.Name, field, err)
				continue
			}
		}
		if value == "" {
			log.Printf("location: provider %s: %s not given at sign-in", p.Name, field)
			continue
		}
		credentials[field] = value
	}
}

// lookupLocation GETs a lookup's URL with the new credential and reads the fact
// from the one account it answers with.
func (s *connectionService) lookupLocation(ctx context.Context, p *provider.Profile, fact locationFact, credentials map[string]interface{}) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, renderEndpoint(fact.URL, credentials), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	if err := applyAuthStrategy(req, resolveAuthStrategy(p.AuthType, p.AuthHeader, p.Params), credentials); err != nil {
		return "", err
	}
	resp, err := s.validationClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("lookup answered %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIdentityResponse+1))
	if err != nil || len(data) > maxIdentityResponse {
		return "", fmt.Errorf("lookup response unreadable or too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var doc interface{}
	if err := dec.Decode(&doc); err != nil {
		return "", fmt.Errorf("lookup response is not JSON")
	}
	account, ok := doc.(map[string]interface{})
	if list, isList := doc.([]interface{}); isList {
		if len(list) != 1 {
			return "", fmt.Errorf("the credential reaches %d accounts, not one", len(list))
		}
		account, ok = list[0].(map[string]interface{})
	}
	if !ok {
		return "", fmt.Errorf("lookup response is not an account")
	}
	value := lookupPath(account, fact.Path)
	if value == "" {
		return "", fmt.Errorf("%q missing from the account", fact.Path)
	}
	return value, nil
}

// renderBaseURL fills an api_base_url template from the credential. A
// placeholder that opens the template stands for an origin and must hold an
// absolute http(s) URL; any other is path-escaped. It returns "" when any
// placeholder stays unfilled.
func renderBaseURL(template string, creds map[string]interface{}) string {
	var out strings.Builder
	rest := template
	for {
		loc := templatePlaceholder.FindStringIndex(rest)
		if loc == nil {
			out.WriteString(rest)
			if !isValidBaseURL(out.String()) {
				return ""
			}
			return out.String()
		}
		out.WriteString(rest[:loc[0]])
		v, _ := creds[rest[loc[0]+1:loc[1]-1]].(string)
		v = strings.TrimSpace(v)
		switch {
		case v == "":
			return ""
		case out.Len() == 0:
			if !isValidBaseURL(v) {
				return ""
			}
			out.WriteString(strings.TrimRight(v, "/"))
		default:
			out.WriteString(url.PathEscape(v))
		}
		rest = rest[loc[1]:]
	}
}

// missingLocation names the placeholders of an api_base_url template the
// credential cannot fill, or, when every one is filled and the result is still
// not an absolute http(s) URL, the opening one. Nil when the address is
// complete or the provider has one address for every account.
func missingLocation(template string, creds map[string]interface{}) []string {
	template = strings.TrimSpace(template)
	if !strings.Contains(template, "{") || renderBaseURL(template, creds) != "" {
		return nil
	}
	var missing []string
	for _, m := range templatePlaceholder.FindAllStringSubmatch(template, -1) {
		if v, _ := creds[m[1]].(string); strings.TrimSpace(v) == "" {
			missing = append(missing, m[1])
		}
	}
	if len(missing) == 0 {
		missing = []string{templatePlaceholder.FindStringSubmatch(template)[1]}
	}
	return missing
}
