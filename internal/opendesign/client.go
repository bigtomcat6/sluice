package opendesign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/outbound"
)

const (
	controlOrigin    = "https://amr-api.open-design.ai"
	cliVersion       = "0.1.4"
	clientProfile    = "prod"
	requestTimeout   = 8 * time.Second
	maxResponseBytes = 128 << 10
	maxWindows       = 32
)

type fieldKind uint8

const (
	fieldScalar fieldKind = iota
	fieldObject
	fieldArray
)

// fieldSpec names an exact upstream field. Case-variant aliases of a known field
// are rejected at the owning boundary so encoding/json's case-insensitive struct
// matching cannot silently replace a protocol value.
type fieldSpec struct {
	name   string
	kind   fieldKind
	fields []fieldSpec
}

func validateExactFields(raw []byte, specs []fieldSpec) bool {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return false
	}
	return validateExactObject(object, specs)
}

func validateExactObject(object map[string]json.RawMessage, specs []fieldSpec) bool {
	exact := make(map[string]fieldSpec, len(specs))
	folded := make([]string, len(specs))
	for i, spec := range specs {
		exact[spec.name] = spec
		folded[i] = spec.name
	}
	for key, value := range object {
		spec, ok := exact[key]
		if !ok {
			// Use the same Unicode folding as encoding/json. strings.ToLower
			// misses aliases such as U+017F LATIN SMALL LETTER LONG S for "s".
			for _, name := range folded {
				if strings.EqualFold(key, name) {
					return false
				}
			}
			continue
		}
		if !validateFieldValue(value, spec) {
			return false
		}
	}
	return true
}

func validateFieldValue(raw json.RawMessage, spec fieldSpec) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		// Presence and nullability are enforced by the typed parser; this pass
		// only owns exact names and container shape.
		return true
	}
	switch spec.kind {
	case fieldObject:
		var object map[string]json.RawMessage
		if json.Unmarshal(trimmed, &object) != nil || object == nil {
			return false
		}
		return validateExactObject(object, spec.fields)
	case fieldArray:
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) != nil {
			return false
		}
		if len(spec.fields) == 0 {
			return true
		}
		for _, item := range items {
			if !validateExactFields(item, spec.fields) {
				return false
			}
		}
	}
	return true
}

func requiredString(raw json.RawMessage, max int) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var value string
	if json.Unmarshal(trimmed, &value) != nil || !validText(value, max) || value != strings.TrimSpace(value) {
		return "", false
	}
	return value, true
}

// Client is the bounded OpenDesign control-plane client. Production callers
// cannot configure an origin; tests replace the unexported RoundTripper.
// Requests carry no Sluice identity: the outbound transport blanks the
// User-Agent and strips router headers.
type Client struct {
	transport http.RoundTripper
}

// NewClient builds the control-plane client. The outbound transport is applied
// in httpClient, so a test that replaces transport still goes through it.
func NewClient() *Client {
	return &Client{transport: controlTransport()}
}

func controlTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// Preserve injected boundary transports used by isolated Core fixtures.
		return http.DefaultTransport
	}
	transport := base.Clone()
	dialer := &net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}
	transport.DialContext = resolvedControlDialContext(net.DefaultResolver.LookupIPAddr, dialer.DialContext)
	return transport
}

func resolvedControlDialContext(lookup func(context.Context, string) ([]net.IPAddr, error), dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || network != "tcp" || net.ParseIP(host) != nil {
			return controlDialContext(dial)(ctx, network, address)
		}
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) > 32 {
			return nil, &net.DNSError{Err: "too many resolved addresses", Name: host}
		}
		families := map[string][]string{}
		seen := map[string]bool{}
		for _, ip := range ips {
			if ip.IP == nil || seen[ip.String()] {
				continue
			}
			seen[ip.String()] = true
			family := "tcp6"
			if ip.IP.To4() != nil {
				family = "tcp4"
			}
			families[family] = append(families[family], net.JoinHostPort(ip.String(), port))
		}
		return controlDialContext(func(ctx context.Context, family, _ string) (net.Conn, error) {
			// Race addresses within each family so an unresponsive DNS answer
			// cannot consume the budget before a healthy address is tried.
			return dialControlAddresses(ctx, family, families[family], dial)
		})(ctx, network, address)
	}
}

func dialControlAddresses(ctx context.Context, network string, addresses []string, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	if len(addresses) == 0 {
		return nil, &net.AddrError{Err: "no suitable address", Addr: network}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		conn net.Conn
		err  error
	}
	results := make(chan outcome)
	for _, address := range addresses {
		go func() {
			conn, err := dial(ctx, network, address)
			select {
			case results <- outcome{conn, err}:
			case <-ctx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}()
	}
	var firstError error
	for range addresses {
		select {
		case result := <-results:
			if err := ctx.Err(); err != nil {
				if result.conn != nil {
					_ = result.conn.Close()
				}
				return nil, err
			}
			if result.err == nil {
				return result.conn, nil
			}
			if firstError == nil {
				firstError = result.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, firstError
}

func controlDialContext(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		// Transport may detach dialing from an individual request's cancellation.
		// Bound both address families under one connection deadline.
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		if network != "tcp" {
			return dial(ctx, network, address)
		}
		// Prefer the working IPv4 path before TLS: a TCP-connected IPv6 path
		// can win Happy Eyeballs yet fail its handshake. No HTTP is replayed,
		// TLS verification is unchanged, and IPv6-only destinations still work.
		preference := requestTimeout / 4
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline)/2 < preference {
			preference = time.Until(deadline) / 2
		}
		type outcome struct {
			conn net.Conn
			err  error
		}
		results := make(chan outcome)
		pending := 0
		start := func(family string) {
			pending++
			go func() {
				conn, err := dial(ctx, family, address)
				select {
				case results <- outcome{conn, err}:
				case <-ctx.Done():
					if conn != nil {
						_ = conn.Close()
					}
				}
			}()
		}
		start("tcp4")
		timer := time.NewTimer(preference)
		defer timer.Stop()
		fallback := timer.C
		ipv6Started := false
		for {
			select {
			case result := <-results:
				pending--
				if err := ctx.Err(); err != nil {
					if result.conn != nil {
						_ = result.conn.Close()
					}
					return nil, err
				}
				if result.err == nil {
					return result.conn, nil
				}
				if !ipv6Started {
					start("tcp6")
					ipv6Started = true
					fallback = nil
					timer.Stop()
				}
				if pending == 0 {
					return nil, result.err
				}
			case <-fallback:
				start("tcp6")
				ipv6Started = true
				fallback = nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
}

func (c *Client) httpClient() *http.Client {
	return &http.Client{
		Transport: outbound.Transport(c.transport),
		Timeout:   requestTimeout,
		// Redirects are never followed; the original response is classified as a
		// fixed protocol error and no redirected request is issued.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (c *Client) newRequest(ctx context.Context, method, path string, body []byte, controlKey string) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, controlOrigin+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if controlKey != "" {
		req.Header.Set("Authorization", "Bearer "+controlKey)
	}
	return req, nil
}

// do performs one request with the response body bound applied before any JSON
// is inspected. Only fixed codes are returned.
func (c *Client) do(req *http.Request, wantStatus int) ([]byte, string) {
	raw, code, _ := c.doValidated(req, wantStatus)
	return raw, code
}

func (c *Client) doValidated(req *http.Request, wantStatus int) ([]byte, string, validationReason) {
	if err := req.Context().Err(); err != nil {
		return nil, transportCode(req.Context(), err), reasonUnknown
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, transportCode(req.Context(), err), reasonUnknown
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		return nil, statusCode(resp.StatusCode), reasonUnknown
	}
	if resp.Body == nil {
		return nil, CodeInvalidResponse, reasonResponseFraming
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, transportCode(req.Context(), err), reasonUnknown
	}
	if len(raw) > maxResponseBytes {
		return nil, CodeResponseTooLarge, reasonUnknown
	}
	if !utf8.Valid(raw) {
		return nil, CodeInvalidResponse, reasonResponseFraming
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return nil, CodeInvalidResponse, reasonResponseFraming
	}
	return raw, "", reasonUnknown
}

func transportCode(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled):
		return CodeCanceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return CodeTimeout
	}
	return CodeNetworkError
}

func statusCode(status int) string {
	switch {
	case status >= 300 && status < 400:
		return CodeRedirectRejected
	case status == http.StatusUnauthorized:
		return CodeAuthRequired
	case status == http.StatusForbidden:
		return CodeForbidden
	case status == http.StatusNotFound:
		return CodeNotFound
	case status == http.StatusRequestTimeout:
		return CodeTimeout
	case status == http.StatusTooManyRequests:
		return CodeRateLimited
	case status == http.StatusBadRequest, status == http.StatusMethodNotAllowed,
		status == http.StatusConflict, status == http.StatusUnsupportedMediaType,
		status == http.StatusUnprocessableEntity:
		return CodeInvalidRequest
	default:
		return CodeUpstreamError
	}
}

func consistentNonEmpty(values ...string) (string, bool) {
	var found string
	for _, value := range values {
		if value == "" {
			continue
		}
		if found != "" && value != found {
			return "", false
		}
		found = value
	}
	return found, true
}

func validText(s string, max int) bool {
	return s != "" && validTextAllowEmpty(s, max)
}

func validTextAllowEmpty(s string, max int) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func parseOptionalTime(raw json.RawMessage) (*time.Time, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	var value string
	if trimmed[0] != '"' || json.Unmarshal(trimmed, &value) != nil {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || t.Year() < 1970 || t.Year() > 9999 {
		return nil, false
	}
	t = t.UTC()
	return &t, true
}

func parseJSONInt(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '"' {
		return 0, false
	}
	n, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func optionalString(raw json.RawMessage) (*string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	var value string
	if json.Unmarshal(trimmed, &value) != nil {
		return nil, false
	}
	return &value, true
}

func optionalDecimalString(raw json.RawMessage) (*string, bool) {
	value, ok := optionalString(raw)
	if !ok {
		return nil, false
	}
	if value == nil {
		return nil, true
	}
	if !validDecimalString(*value, true) {
		return nil, false
	}
	return value, true
}

func optionalUintString(raw json.RawMessage) (*string, bool) {
	value, ok := optionalString(raw)
	if !ok {
		return nil, false
	}
	if value == nil {
		return nil, true
	}
	if !validUintString(*value) {
		return nil, false
	}
	return value, true
}

// optionalCredit accepts the native decimal string plus the numeric form used by
// some account summaries. The exact digits are retained; no float conversion.
func optionalCredit(raw json.RawMessage) (*string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	var value string
	if trimmed[0] == '"' {
		if json.Unmarshal(trimmed, &value) != nil {
			return nil, false
		}
	} else {
		var number json.Number
		if json.Unmarshal(trimmed, &number) != nil {
			return nil, false
		}
		value = number.String()
	}
	if !validUintString(value) {
		return nil, false
	}
	return &value, true
}

func optionalPositiveRate(raw json.RawMessage) (*string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	var value string
	if trimmed[0] == '"' {
		if json.Unmarshal(trimmed, &value) != nil {
			return nil, false
		}
	} else {
		var number json.Number
		if json.Unmarshal(trimmed, &number) != nil {
			return nil, false
		}
		value = number.String()
	}
	rate, ok := new(big.Rat).SetString(value)
	if !ok || rate.Sign() <= 0 {
		return nil, false
	}
	return &value, true
}

func validDecimalString(s string, allowNegative bool) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' {
		if !allowNegative {
			return false
		}
		i++
	}
	start := i
	for i < len(s) && isASCIIDigit(s[i]) {
		i++
	}
	if i == start {
		return false
	}
	if i == len(s) {
		return true
	}
	if s[i] != '.' {
		return false
	}
	i++
	start = i
	for i < len(s) && isASCIIDigit(s[i]) {
		i++
	}
	return i > start && i == len(s)
}

func validUintString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

func positiveUintString(s string) bool {
	if !validUintString(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return true
		}
	}
	return false
}

func uintStringGreater(a, b string) bool {
	ai, okA := new(big.Int).SetString(a, 10)
	bi, okB := new(big.Int).SetString(b, 10)
	return okA && okB && ai.Cmp(bi) > 0
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
