package opendesign

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	activationOrigin = "https://open-design.ai"
	activationPath   = "/cloud/cli/activate"
)

// hostname is a package variable so tests can replace os.Hostname.
var hostname = os.Hostname

// deviceHost reports this machine's host name for the device login body, the
// same field magpie fills with os.Hostname(). Values outside 1-64 bytes of
// visible ASCII fall back to "localhost".
func deviceHost() string {
	name, err := hostname()
	if err != nil {
		return "localhost"
	}
	name = strings.TrimSpace(name)
	if len(name) < 1 || len(name) > 64 {
		return "localhost"
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] > 0x7e {
			return "localhost"
		}
	}
	return name
}

type startRequest struct {
	CLIVersion string `json:"cliVersion"`
	Host       string `json:"host"`
	Profile    string `json:"profile"`
}

type startResponse struct {
	DeviceID           string          `json:"deviceId"`
	DeviceSecret       string          `json:"deviceSecret"`
	UserCode           string          `json:"userCode"`
	ActivationURL      string          `json:"activationUrl"`
	PollIntervalSecond int             `json:"pollIntervalSeconds"`
	ExpiresAt          json.RawMessage `json:"expiresAt"`
}

var startFields = []fieldSpec{
	{name: "deviceId"},
	{name: "deviceSecret"},
	{name: "userCode"},
	{name: "activationUrl"},
	{name: "pollIntervalSeconds"},
	{name: "expiresAt"},
}

// Start creates a device authorization. The request is unauthenticated, carries
// no Cookie, and uses the fixed compatibility cliVersion rather than a
// Sluice build version.
func (c *Client) Start(ctx context.Context) (DeviceGrant, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	body, err := json.Marshal(startRequest{CLIVersion: cliVersion, Host: deviceHost(), Profile: clientProfile})
	if err != nil {
		return DeviceGrant{}, &Error{Code: CodeInvalidRequest}
	}
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v1/cli/device-authorizations", body, "")
	if err != nil {
		return DeviceGrant{}, &Error{Code: CodeInvalidRequest}
	}
	raw, code := c.do(req, http.StatusCreated)
	if code != "" {
		return DeviceGrant{}, &Error{Code: code}
	}
	if !validateExactFields(raw, startFields) {
		return DeviceGrant{}, &Error{Code: CodeInvalidResponse}
	}
	var wire startResponse
	if json.Unmarshal(raw, &wire) != nil {
		return DeviceGrant{}, &Error{Code: CodeInvalidResponse}
	}
	if !validText(wire.DeviceID, 512) || !validText(wire.DeviceSecret, 8192) || !validText(wire.UserCode, 256) ||
		wire.PollIntervalSecond <= 0 {
		return DeviceGrant{}, &Error{Code: CodeInvalidResponse}
	}
	expires, ok := parseOptionalTime(wire.ExpiresAt)
	if !ok || expires == nil {
		return DeviceGrant{}, &Error{Code: CodeInvalidResponse}
	}
	activation, err := ValidateActivationURL(wire.ActivationURL, wire.DeviceID, wire.UserCode)
	if err != nil {
		return DeviceGrant{}, &Error{Code: CodeInvalidResponse}
	}
	return DeviceGrant{
		DeviceID:         wire.DeviceID,
		DeviceSecret:     wire.DeviceSecret,
		UserCode:         wire.UserCode,
		ActivationURL:    activation,
		ExpiresAt:        *expires,
		PollAfterSeconds: wire.PollIntervalSecond,
	}, nil
}

type pollResponse struct {
	Status     json.RawMessage `json:"status"`
	ControlKey *string         `json:"controlKey"`
	User       *struct {
		ControlKey *string `json:"controlKey"`
	} `json:"user"`
}

var pollUserFields = []fieldSpec{
	{name: "controlKey"},
	{name: "runtimeKey"},
	{name: "id"},
	{name: "appUserId"},
	{name: "email"},
	{name: "name"},
	{name: "displayName"},
}

var pollFields = []fieldSpec{
	{name: "status"},
	{name: "controlKey"},
	{name: "runtimeKey"},
	{name: "user", kind: fieldObject, fields: pollUserFields},
}

// Poll exchanges the device secret for the control key once approved. Only the
// control key is retained; runtime keys and user identity from this response are
// intentionally not decoded.
func (c *Client) Poll(ctx context.Context, grant DeviceGrant) (TokenResult, error) {
	if !validText(grant.DeviceID, 512) || !validText(grant.DeviceSecret, 8192) {
		return TokenResult{}, &Error{Code: CodeInvalidRequest}
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	body, err := json.Marshal(struct {
		DeviceSecret string `json:"deviceSecret"`
	}{DeviceSecret: grant.DeviceSecret})
	if err != nil {
		return TokenResult{}, &Error{Code: CodeInvalidRequest}
	}
	path := "/api/v1/cli/device-authorizations/" + url.PathEscape(grant.DeviceID) + "/token"
	req, err := c.newRequest(ctx, http.MethodPost, path, body, "")
	if err != nil {
		return TokenResult{}, &Error{Code: CodeInvalidRequest}
	}
	raw, code, reason := c.doValidated(req, http.StatusOK)
	if code != "" {
		return TokenResult{}, &Error{Code: code, reason: reason}
	}
	if !validateExactFields(raw, pollFields) {
		return TokenResult{}, invalidResponse(reasonExactShapeOrAlias)
	}
	var wire pollResponse
	if json.Unmarshal(raw, &wire) != nil {
		return TokenResult{}, invalidResponse(reasonTypedDecode)
	}
	statusValue, statusPresent := "", false
	if len(bytes.TrimSpace(wire.Status)) > 0 {
		var value string
		if json.Unmarshal(wire.Status, &value) != nil || value == "" || value != strings.TrimSpace(value) {
			return TokenResult{}, invalidResponse(reasonTokenStatusInvalid)
		}
		statusValue, statusPresent = value, true
	}
	var top, nested string
	if wire.ControlKey != nil {
		top = *wire.ControlKey
	}
	if wire.User != nil && wire.User.ControlKey != nil {
		nested = *wire.User.ControlKey
	}
	if top != "" && nested != "" && top != nested {
		return TokenResult{}, invalidResponse(reasonControlKeyConflict)
	}
	key := top
	if key == "" {
		key = nested
	}
	if key != "" && (!validText(key, 8192) || key != strings.TrimSpace(key)) {
		return TokenResult{}, invalidResponse(reasonControlKeyInvalid)
	}

	if !statusPresent {
		// The community parsers treat a successful status-less token response
		// with a control key as approval. A missing key remains malformed.
		if key == "" {
			return TokenResult{}, invalidResponse(reasonTokenStatusAndKeyMissing)
		}
		return TokenResult{Status: TokenStatusApproved, ControlKey: key}, nil
	}
	switch statusValue {
	case TokenStatusApproved:
		if key == "" {
			return TokenResult{}, invalidResponse(reasonControlKeyMissing)
		}
		return TokenResult{Status: TokenStatusApproved, ControlKey: key}, nil
	case TokenStatusPending, TokenStatusDenied, TokenStatusRejected, TokenStatusCanceled, TokenStatusExpired:
		// A key on a non-approved state is ignored so a malformed or stale
		// response can never grant authority.
		return TokenResult{Status: statusValue}, nil
	default:
		return TokenResult{}, invalidResponse(reasonTokenStatusUnsupported)
	}
}

// ValidateActivationURL accepts only the exact official HTTPS activation origin,
// path, port (empty or 443), and exactly the two verified query values. It
// returns a canonical URL without userinfo, fragment, port, extra query, or
// duplicate parameters.
func ValidateActivationURL(raw, deviceID, userCode string) (string, error) {
	if !validText(deviceID, 512) || !validText(userCode, 256) || strings.Contains(raw, "#") {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil ||
		u.RawPath != "" || u.EscapedPath() != activationPath ||
		u.Fragment != "" || u.RawFragment != "" {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	if !strings.EqualFold(u.Hostname(), "open-design.ai") {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	if u.RawQuery == "" {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) != 2 {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	devices, users := query["deviceId"], query["userCode"]
	if len(devices) != 1 || len(users) != 1 || devices[0] != deviceID || users[0] != userCode {
		return "", &Error{Code: CodeInvalidActivationURL}
	}
	canonical := url.Values{}
	canonical.Set("deviceId", deviceID)
	canonical.Set("userCode", userCode)
	return activationOrigin + activationPath + "?" + canonical.Encode(), nil
}

type workspaceResponse struct {
	ActiveWorkspaceID string `json:"activeWorkspaceId"`
	WorkspaceID       string `json:"workspaceId"`
	WorkspaceMemberID string `json:"workspaceMemberId"`
	WorkspaceName     string `json:"workspaceName"`
	TeamName          string `json:"teamName"`
	DisplayName       string `json:"displayName"`
	WorkspaceType     string `json:"workspaceType"`
	UserID            string `json:"userId"`
	AppUserID         string `json:"appUserId"`
	Email             string `json:"email"`
	Name              string `json:"name"`
	Membership        *struct {
		WorkspaceMemberID string `json:"workspaceMemberId"`
	} `json:"membership"`
	User *struct {
		ID          string `json:"id"`
		AppUserID   string `json:"appUserId"`
		Email       string `json:"email"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"user"`
}

var membershipFields = []fieldSpec{
	{name: "workspaceMemberId"},
}

var workspaceUserFields = []fieldSpec{
	{name: "id"},
	{name: "appUserId"},
	{name: "email"},
	{name: "name"},
	{name: "displayName"},
}

var workspaceFields = []fieldSpec{
	{name: "activeWorkspaceId"},
	{name: "workspaceId"},
	{name: "workspaceMemberId"},
	{name: "workspaceName"},
	{name: "teamName"},
	{name: "displayName"},
	{name: "workspaceType"},
	{name: "personalMembershipTier"},
	{name: "userId"},
	{name: "appUserId"},
	{name: "email"},
	{name: "name"},
	{name: "membership", kind: fieldObject, fields: membershipFields},
	{name: "user", kind: fieldObject, fields: workspaceUserFields},
}

// CurrentWorkspace resolves the authorized account's current workspace and
// member identity once. The caller must treat the result as authoritative and
// keep it fixed after binding.
func (c *Client) CurrentWorkspace(ctx context.Context, controlKey string) (Workspace, error) {
	if !validText(controlKey, 8192) {
		return Workspace{}, &Error{Code: CodeInvalidRequest}
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/workspaces/current", nil, controlKey)
	if err != nil {
		return Workspace{}, &Error{Code: CodeInvalidRequest}
	}
	raw, code, reason := c.doValidated(req, http.StatusOK)
	if code != "" {
		return Workspace{}, &Error{Code: code, reason: reason}
	}
	if !validateExactFields(raw, workspaceFields) {
		return Workspace{}, invalidResponse(reasonExactShapeOrAlias)
	}
	var wire workspaceResponse
	if json.Unmarshal(raw, &wire) != nil {
		return Workspace{}, invalidResponse(reasonTypedDecode)
	}

	workspaceID, ok := consistentNonEmpty(wire.ActiveWorkspaceID, wire.WorkspaceID)
	if !ok || !validText(workspaceID, 512) {
		if ok && workspaceID == "" {
			return Workspace{}, invalidResponse(reasonWorkspaceMissing)
		}
		return Workspace{}, invalidResponse(reasonWorkspaceInvalid)
	}
	memberValues := []string{wire.WorkspaceMemberID}
	if wire.Membership != nil {
		memberValues = append(memberValues, wire.Membership.WorkspaceMemberID)
	}
	memberID, ok := consistentNonEmpty(memberValues...)
	if !ok || !validText(memberID, 512) {
		if ok && memberID == "" {
			return Workspace{}, invalidResponse(reasonMemberMissing)
		}
		return Workspace{}, invalidResponse(reasonMemberInvalid)
	}

	var userName, userDisplayName, userEmail string
	userValues := []string{wire.UserID, wire.AppUserID}
	if wire.User != nil {
		userValues = append(userValues, wire.User.ID, wire.User.AppUserID)
		userName = wire.User.Name
		userDisplayName = wire.User.DisplayName
		userEmail = wire.User.Email
	}
	userName = firstNonEmpty(userName, wire.Name)
	userDisplayName = firstNonEmpty(userDisplayName, wire.DisplayName)
	userEmail = firstNonEmpty(userEmail, wire.Email)
	// These optional fields are not established aliases. Validate each without
	// choosing an authoritative account ID; retain them only to protect labels.
	for _, id := range userValues {
		if !validTextAllowEmpty(id, 512) {
			return Workspace{}, invalidResponse(reasonUserIdentityInvalid)
		}
	}

	ids := append([]string{workspaceID, memberID}, userValues...)
	accountLabel := maskedAccountLabel(ids, userName, userDisplayName, userEmail)
	workspaceLabel := safeDisplayLabel(firstNonEmpty(wire.WorkspaceName, wire.TeamName, wire.DisplayName), 128, ids...)
	if workspaceLabel == "" {
		switch strings.ToLower(strings.TrimSpace(wire.WorkspaceType)) {
		case "team":
			workspaceLabel = "Team workspace"
		case "personal":
			workspaceLabel = "Personal workspace"
		default:
			workspaceLabel = "OpenDesign workspace"
		}
		workspaceLabel = safeDisplayLabel(workspaceLabel, 128, ids...)
	}
	return Workspace{
		WorkspaceID:    workspaceID,
		MemberID:       memberID,
		AccountLabel:   accountLabel,
		WorkspaceLabel: workspaceLabel,
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// maskedAccountLabel prefers a masked display name and falls back to a masked
// email local part. Raw email and authoritative identifiers never become labels.
func maskedAccountLabel(ids []string, values ...string) string {
	for _, value := range values {
		value = safeDisplayLabel(value, 256, ids...)
		if value == "" {
			continue
		}
		if strings.Contains(value, "@") {
			return value
		}
		if label := maskName(value); label != "" && !containsPrivateID(label, ids) {
			return label
		}
	}
	return safeDisplayLabel("OpenDesign account", 256, ids...)
}

// safeDisplayLabel masks embedded email local parts and rejects any label that
// contains an authoritative workspace, member, or user identifier.
func safeDisplayLabel(value string, max int, ids ...string) string {
	value = cleanLabel(value, max)
	if value == "" {
		return ""
	}
	if containsPrivateID(value, ids) {
		return ""
	}
	value = cleanLabel(maskEmailTokens(value), max)
	if containsPrivateID(value, ids) {
		return ""
	}
	return value
}

func containsPrivateID(value string, ids []string) bool {
	for _, id := range ids {
		if id != "" && strings.Contains(value, id) {
			return true
		}
	}
	return false
}

func maskEmailTokens(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); {
		at := strings.IndexByte(value[i:], '@')
		if at < 0 {
			out.WriteString(value[i:])
			break
		}
		at += i
		start := at
		for start > i && !isEmailDelimiter(value[start-1]) {
			start--
		}
		end := at + 1
		// A domain ends at punctuation, not at the next delimiter, so adjacent
		// addresses such as "a@x.invalid|b@y.invalid" are masked independently.
		for end < len(value) && isEmailDomainByte(value[end]) {
			end++
		}
		token := value[start:end]
		local, domain, ok := strings.Cut(token, "@")
		if !ok || local == "" || domain == "" {
			if local == "" && domain != "" {
				// An @ with a domain but no identifiable local part means
				// adjacent tokens are ambiguous. Reject the whole label so
				// callers use the generic fallback instead of exposing a raw
				// address.
				return ""
			}
			out.WriteString(value[i : at+1])
			i = at + 1
			continue
		}
		first, _ := utf8.DecodeRuneInString(local)
		out.WriteString(value[i:start])
		out.WriteRune(first)
		out.WriteString("***@")
		out.WriteString(domain)
		i = end
	}
	return out.String()
}

func isEmailDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '<', '>', '(', ')', '[', ']', '{', '}', '"', '\'', ',', ';', ':', '/', '\\',
		'|', '&', '=', '?', '!':
		return true
	default:
		return false
	}
}

func isEmailDomainByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	case b == '-', b == '.', b == '_':
		return true
	case b >= utf8.RuneSelf:
		// Keep UTF-8 domain bytes together; cleanLabel has already validated
		// and stripped control characters.
		return true
	default:
		return false
	}
}

func maskName(value string) string {
	runes := []rune(strings.TrimSpace(value))
	switch len(runes) {
	case 0:
		return ""
	case 1:
		return string(runes[0]) + "***"
	default:
		return string(runes[0]) + "***" + string(runes[len(runes)-1])
	}
}

func cleanLabel(value string, max int) string {
	value = strings.TrimSpace(value)
	if value == "" || max <= 0 || !utf8.ValidString(value) {
		return ""
	}
	var b strings.Builder
	for _, r := range value {
		if unicode.IsControl(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
