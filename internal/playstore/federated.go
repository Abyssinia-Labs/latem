package playstore

// Keyless credentials (LAT-48): what google-github-actions/auth leaves a job
// that has an identity token, so that reading a track needs no service
// account key.
//
// Two forms, both from the auth step:
//
//   - The credentials file it writes and names in GOOGLE_APPLICATION_CREDENTIALS,
//     of type external_account. It says where to ask for the job's identity
//     token (the agent's loopback endpoint, with the job's request secret in a
//     header), which workload identity provider to present it to, and which
//     service account to act as. fastlane supply reads the same file.
//   - An access token it was asked for with token_format: access_token, passed
//     to the step in GOOGLE_OAUTH_ACCESS_TOKEN.
//
// The trade goes to Google's own STS and IAM Credentials endpoints, never to a
// token_url or an impersonation host a file names, as a key file's token_uri is
// not read either. The file decides only where the identity token comes from,
// the provider, and the service account. Where it comes from is a file, or a
// URL on loopback, since the request carries the file's headers and a Latem
// job's token comes from the agent on the same machine; an executable source
// is refused and never run.
//
// What the file holds is a credential: its headers carry the job's request
// secret. No error here quotes the file, a header, a token or an answer that
// could hold one; they name a field, a host, a status, or Google's or the
// agent's own message.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"
)

const (
	// EnvCredentials names the credentials file google-github-actions/auth
	// writes, as every Google client library reads it.
	EnvCredentials = "GOOGLE_APPLICATION_CREDENTIALS" //nolint:gosec // a variable's name, not a credential
	// EnvAccessToken holds an access token a step already has: the auth
	// action's access_token output, for one.
	EnvAccessToken = "GOOGLE_OAUTH_ACCESS_TOKEN" //nolint:gosec // a variable's name, not a credential

	// DefaultSTSURL is Google's Security Token Service, where an identity
	// token is traded for a federated access token.
	DefaultSTSURL = "https://sts.googleapis.com/v1/token" //nolint:gosec // an address, not a credential
	// DefaultIAMCredentialsURL is where a federated identity asks to act as a
	// service account.
	DefaultIAMCredentialsURL = "https://iamcredentials.googleapis.com" //nolint:gosec // an address, not a credential

	// The STS token is only good for asking IAM Credentials for the service
	// account's, which then carries the Play scope.
	cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

	// maxCredentialsFile bounds what is read from GOOGLE_APPLICATION_CREDENTIALS.
	// The auth action's is under 1 KiB.
	maxCredentialsFile = 64 << 10
	// maxAccessToken bounds an access token. Google's are a few hundred bytes.
	maxAccessToken = 8192
)

// The step names an Error carries, so a caller can say which trade failed.
const (
	// StepExchange is Google's STS refusing the identity token.
	StepExchange = "exchange"
	// StepImpersonate is IAM Credentials refusing to let the federated
	// identity act as the service account.
	StepImpersonate = "impersonate"
)

// ExternalAccount is a parsed external_account credentials file.
type ExternalAccount struct {
	// Audience is the workload identity provider, as STS names it:
	// //iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/POOL/providers/PROVIDER.
	Audience string
	// ServiceAccount is the address the federated identity acts as, the one
	// invited in Play Console.
	ServiceAccount string
	// SourceHost is the host the identity token is asked from, for messages.
	SourceHost string

	source subjectSource
	// subjectTokenType is the file's subject_token_type, given to STS as it is.
	subjectTokenType string
}

// Provider is the workload identity provider's resource name, without the
// //iam.googleapis.com/ in front, as the auth action's input writes it.
func (a *ExternalAccount) Provider() string {
	return strings.TrimPrefix(a.Audience, "//iam.googleapis.com/")
}

type subjectSource struct {
	file    string
	url     string
	headers map[string]string
	// field is the JSON field the token is in; "" when the answer is the token.
	field string
}

var impersonationPath = regexp.MustCompile(`^/v1/projects/-/serviceAccounts/([^/:]+@[^/:]+):generateAccessToken$`)

// IsExternalAccount reports a credentials file of type external_account. A
// file of any other type, a gcloud login or a key, is not this package's to
// read from the environment: a key is PLAY_SERVICE_ACCOUNT_JSON.
func IsExternalAccount(data []byte) bool {
	var file struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(data, &file) == nil && file.Type == "external_account"
}

// ParseExternalAccount reads the file google-github-actions/auth writes.
//
// No error here wraps the JSON decoder's, which quotes the input, and none
// quotes a header or a URL's query.
func ParseExternalAccount(data []byte) (*ExternalAccount, error) {
	var file struct {
		Type             string `json:"type"`
		Audience         string `json:"audience"`
		SubjectTokenType string `json:"subject_token_type"`
		Impersonation    string `json:"service_account_impersonation_url"`
		CredentialSource *struct {
			File       string            `json:"file"`
			URL        string            `json:"url"`
			Executable json.RawMessage   `json:"executable"`
			Headers    map[string]string `json:"headers"`
			Format     struct {
				Type  string `json:"type"`
				Field string `json:"subject_token_field_name"`
			} `json:"format"`
		} `json:"credential_source"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, errors.New("not JSON: it should be the credentials file the auth step wrote, whole")
	}
	if file.Type != "external_account" {
		return nil, fmt.Errorf("its type is %q, want external_account", printable(file.Type))
	}
	if !strings.HasPrefix(file.Audience, "//iam.googleapis.com/") ||
		!strings.Contains(file.Audience, "/workloadIdentityPools/") || !strings.Contains(file.Audience, "/providers/") {
		return nil, fmt.Errorf("its audience is %q, want a workload identity provider, "+
			"//iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/POOL/providers/PROVIDER",
			printable(file.Audience))
	}
	switch file.SubjectTokenType {
	case "urn:ietf:params:oauth:token-type:jwt", "urn:ietf:params:oauth:token-type:id_token":
	default:
		return nil, fmt.Errorf("its subject_token_type is %q, want an OIDC token "+
			"(urn:ietf:params:oauth:token-type:jwt)", printable(file.SubjectTokenType))
	}

	if file.Impersonation == "" {
		return nil, errors.New("it names no service account to act as: Play Console grants access to a " +
			"service account's address, so give the auth step a service_account")
	}
	imp, err := url.Parse(file.Impersonation)
	var m []string
	if err == nil {
		m = impersonationPath.FindStringSubmatch(imp.Path)
	}
	if m == nil || imp.Scheme != "https" {
		return nil, errors.New("its service_account_impersonation_url is not an IAM Credentials " +
			"generateAccessToken URL for one service account")
	}

	cs := file.CredentialSource
	if cs == nil {
		return nil, errors.New("it has no credential_source, so it does not say where the identity token comes from")
	}
	if len(cs.Executable) > 0 {
		return nil, errors.New("its credential_source is an executable, which latem never runs: " +
			"a Latem job's identity token comes from the agent's url")
	}
	src := subjectSource{file: cs.File, url: cs.URL, headers: cs.Headers}
	switch {
	case cs.File != "" && cs.URL != "":
		return nil, errors.New("its credential_source names both a file and a url; it should name one")
	case cs.File == "" && cs.URL == "":
		return nil, errors.New("its credential_source names neither a file nor a url")
	}
	switch cs.Format.Type {
	case "", "text":
	case "json":
		if cs.Format.Field == "" {
			return nil, errors.New("its credential_source format is json with no subject_token_field_name")
		}
		src.field = cs.Format.Field
	default:
		return nil, fmt.Errorf("its credential_source format is %q, want json or text", printable(cs.Format.Type))
	}

	host := "file " + cs.File
	if cs.URL != "" {
		u, err := url.Parse(cs.URL)
		if err != nil || u.Host == "" {
			return nil, errors.New("its credential_source url is not a URL")
		}
		// The request carries the file's headers, and with them the job's
		// request secret. A Latem job's token comes from the agent on this
		// machine, so they go to loopback and nowhere else.
		if (u.Scheme != "http" && u.Scheme != "https") || !loopback(u.Hostname()) {
			return nil, fmt.Errorf("its credential_source url is %s on %s: an identity token is asked for "+
				"from the agent on this machine's loopback only", u.Scheme, u.Host)
		}
		host = u.Host
	}
	return &ExternalAccount{Audience: file.Audience, ServiceAccount: m[1], SourceHost: host, source: src,
		subjectTokenType: file.SubjectTokenType}, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParseAccessToken checks that value is one printable word, and says nothing
// about it otherwise.
func ParseAccessToken(value string) (string, error) {
	token := strings.TrimSpace(value)
	switch {
	case token == "":
		return "", errors.New("it is empty")
	case len(token) > maxAccessToken:
		return "", fmt.Errorf("it is %d bytes, longer than any access token", len(token))
	}
	for _, r := range token {
		if r > unicode.MaxASCII || !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return "", errors.New("it is not one printable word: it should be the access token alone")
		}
	}
	return token, nil
}

// SourceError is the identity token's source refusing to give one: the
// agent's loopback endpoint, in its own words, such as a denial code.
type SourceError struct {
	Status  int
	Message string
}

func (e *SourceError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

// SourceFailure is the identity token's source giving none without refusing:
// it could not be reached or read, or its answer held no token. Host is where
// the token was asked from, or the file it was read from. The message, like
// every one here, quotes no header and no token.
type SourceFailure struct {
	Host string
	Err  error
}

func (e *SourceFailure) Error() string { return e.Err.Error() }
func (e *SourceFailure) Unwrap() error { return e.Err }

// FederatedToken trades the job's identity token for an access token for the
// file's service account, scoped to the Play Developer API: the identity
// token from its source, then STS, then IAM Credentials.
//
// Two POSTs, to Google's token services. Neither touches Play.
func (c *Client) FederatedToken(ctx context.Context, a *ExternalAccount) (string, error) {
	subject, err := c.subjectToken(ctx, a.source, a.SourceHost)
	if err != nil {
		var refused *SourceError
		if errors.As(err, &refused) {
			return "", err
		}
		return "", &SourceFailure{Host: a.SourceHost, Err: err}
	}
	federated, err := c.exchange(ctx, a.Audience, a.subjectTokenType, subject)
	if err != nil {
		return "", err
	}
	return c.impersonate(ctx, federated, a.ServiceAccount)
}

func (c *Client) subjectToken(ctx context.Context, src subjectSource, host string) (string, error) {
	var raw []byte
	if src.file != "" {
		data, err := readLimited(src.file, maxCredentialsFile)
		if err != nil {
			return "", fmt.Errorf("read the identity token from %s: %w", src.file, pathError(err))
		}
		raw = data
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.url, nil)
		if err != nil {
			return "", errors.New("the credential_source url is not a URL")
		}
		for k, v := range src.headers {
			req.Header.Set(k, v)
		}
		resp, err := c.http().Do(req)
		if err != nil {
			return "", fmt.Errorf("ask %s for an identity token: %w", host, unwrapURL(err))
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err = io.ReadAll(io.LimitReader(resp.Body, maxCredentialsFile))
		if err != nil {
			return "", fmt.Errorf("read the identity token from %s: %w", host, unwrapURL(err))
		}
		if resp.StatusCode != http.StatusOK {
			// The agent answers {"message": …}, and GitHub's endpoint the same.
			// Nothing else of the body is repeated.
			var doc struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(raw, &doc)
			return "", &SourceError{Status: resp.StatusCode, Message: shorten(printable(doc.Message), 300)}
		}
	}

	token := string(bytes.TrimSpace(raw))
	if src.field != "" {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			return "", fmt.Errorf("the identity token from %s is not JSON", host)
		}
		value, ok := doc[src.field].(string)
		if !ok {
			return "", fmt.Errorf("the answer from %s has no %q", host, printable(src.field))
		}
		token = value
	}
	if _, err := ParseAccessToken(token); err != nil {
		return "", fmt.Errorf("the identity token from %s: %w", host, err)
	}
	return token, nil
}

// exchange is RFC 8693 at Google's STS.
func (c *Client) exchange(ctx context.Context, audience, subjectType, subject string) (string, error) {
	endpoint := c.STSURL
	if endpoint == "" {
		endpoint = DefaultSTSURL
	}
	form := url.Values{
		"grant_type":           {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"audience":             {audience},
		"scope":                {cloudPlatformScope},
		"requested_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
		"subject_token":        {subject},
		"subject_token_type":   {subjectType},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http().Do(req)
	if err != nil {
		return "", unwrapURL(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	if resp.StatusCode != http.StatusOK {
		return "", &Error{Status: resp.StatusCode, Code: body.Error, Message: body.Description, Step: StepExchange}
	}
	if decodeErr != nil || body.AccessToken == "" {
		return "", &Error{Status: resp.StatusCode, Message: "STS answered with no token", Step: StepExchange}
	}
	return body.AccessToken, nil
}

// impersonate asks IAM Credentials for the service account's token. Its
// lifetime covers one check, as a key's does.
func (c *Client) impersonate(ctx context.Context, federated, account string) (string, error) {
	base := c.IAMCredentialsURL
	if base == "" {
		base = DefaultIAMCredentialsURL
	}
	endpoint := fmt.Sprintf("%s/v1/projects/-/serviceAccounts/%s:generateAccessToken", base, url.PathEscape(account))
	payload, err := json.Marshal(map[string]any{
		"scope":    []string{scope},
		"lifetime": fmt.Sprintf("%ds", int(tokenLifetime.Seconds())),
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+federated)
	resp, err := c.http().Do(req)
	if err != nil {
		return "", unwrapURL(err)
	}
	defer func() { _ = resp.Body.Close() }()

	body := io.LimitReader(resp.Body, 1<<20)
	if resp.StatusCode != http.StatusOK {
		e := googleError(resp.StatusCode, body)
		e.Step = StepImpersonate
		return "", e
	}
	var doc struct {
		AccessToken string `json:"accessToken"`
	}
	if json.NewDecoder(body).Decode(&doc) != nil || doc.AccessToken == "" {
		return "", &Error{Status: resp.StatusCode, Message: "IAM Credentials answered with no token", Step: StepImpersonate}
	}
	return doc.AccessToken, nil
}

// googleError reads the error document every Google API answers with.
func googleError(status int, body io.Reader) *Error {
	var doc struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.NewDecoder(body).Decode(&doc)
	e := &Error{Status: status, Code: doc.Error.Status, Message: doc.Error.Message}
	for _, d := range doc.Error.Details {
		if d.Reason != "" {
			e.Reason = d.Reason
			break
		}
	}
	return e
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // a path the person or the auth step named
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("it is over %d KiB, larger than any credentials file", limit>>10)
	}
	return data, nil
}

// ReadCredentialsFile reads the file GOOGLE_APPLICATION_CREDENTIALS names,
// bounded. Its error says only what went wrong, such as not found, permission
// denied or too large: never the file's contents, and not the path, which the
// caller names.
func ReadCredentialsFile(path string) ([]byte, error) {
	data, err := readLimited(path, maxCredentialsFile)
	if err != nil {
		return nil, pathError(err)
	}
	return data, nil
}

// pathError is an *os.PathError's cause alone, without its operation or
// path, so the caller says which file in its own words.
func pathError(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// unwrapURL drops the URL net/http puts in front of a transport error. A
// GitHub request URL is not secret, but there is no reason to repeat it.
func unwrapURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// printable keeps a value from a file or an answer to what a terminal can show
// on one line.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
}

func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
