package pii

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"sluice/internal/outbound"
	"sluice/internal/platform"
)

// errCanceled is the caller's or Core lifetime's cancellation. It is not an
// error code: a canceled download keeps its safe part and reports no failure.
var errCanceled = errors.New("privacy model operation canceled")

// Redirect failures never expose the URL or Location value that caused them.
var (
	errUnsafeRedirect = errors.New("privacy model redirect refused")
	errRedirectLimit  = errors.New("privacy model redirect limit")
)

// maxArtifactRedirects bounds the redirect chain. The pinned GitHub release
// and Hugging Face resolve endpoints both deliver bytes through a short chain
// of HTTPS redirects to their object stores; more hops than this is not a
// pinned artifact download.
const maxArtifactRedirects = 5

// checkArtifactRedirect allows a bounded HTTPS-only redirect chain while
// rebuilding each follow-up request from scratch. The redirect target must be
// an absolute HTTPS URL without userinfo, must not repeat an earlier hop, and
// receives only the range semantics needed to resume. Authorization, Cookie,
// referer and any other header are never inherited.
func checkArtifactRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxArtifactRedirects {
		return errRedirectLimit
	}
	if req == nil || req.URL == nil {
		return errUnsafeRedirect
	}
	if !strings.EqualFold(req.URL.Scheme, "https") || req.URL.Host == "" || req.URL.User != nil {
		return errUnsafeRedirect
	}
	for _, prior := range via {
		if prior != nil && prior.URL != nil && prior.URL.String() == req.URL.String() {
			return errUnsafeRedirect
		}
	}
	var rangeHeader string
	if len(via) > 0 && via[len(via)-1] != nil {
		rangeHeader = via[len(via)-1].Header.Get("Range")
	}
	req.Header = make(http.Header)
	req.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	// Never keep a custom Host from an earlier hop: the request must address
	// exactly the parsed redirect target.
	req.Host = ""
	return nil
}

// validateArtifactURL rejects a manifest URL that would authenticate to the
// artifact host. Production manifest URLs are fixed HTTPS constants; plain HTTP
// is accepted only for a loopback test fixture, never for a real artifact host.
// Userinfo is never accepted.
func validateArtifactURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return errUnsafeRedirect
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		host := parsed.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errUnsafeRedirect
	default:
		return errUnsafeRedirect
	}
}

// downloadClient builds a client that cannot inherit cookies, an overall short
// timeout, or a redirect policy from an injected transport. Only the transport
// is kept so tests can observe the same HTTP path.
func downloadClient(deps InstallDeps) *http.Client {
	var transport http.RoundTripper
	if deps.Client != nil {
		transport = deps.Client.Transport
	}
	return &http.Client{
		Transport:     outbound.Transport(transport),
		CheckRedirect: checkArtifactRedirect,
	}
}

// fetchArtifact downloads url into part, resuming a verified private part with
// a Range request, and only returns nil after the exact wanted digest (and
// expected size, when non-negative) is proven from the part's bytes.
func fetchArtifact(ctx context.Context, deps InstallDeps, url, part string, expectedSize, maxSize int64, want string, progress func(int64)) error {
	if want == "" || url == "" || part == "" {
		return codeError(CodeDownloadCorrupt)
	}
	if err := validateArtifactURL(url); err != nil {
		return codeError(CodeDownloadFailed)
	}
	if maxSize <= 0 {
		maxSize = maxHelperArchiveBytes
	}
	if expectedSize >= 0 && expectedSize > maxSize {
		return codeError(CodeDownloadCorrupt)
	}
	have, err := resumePoint(part, expectedSize, maxSize)
	if err != nil {
		return err
	}
	if expectedSize >= 0 && have == expectedSize {
		if err := verifyPart(ctx, part, expectedSize, want); err != nil {
			return err
		}
		if err := syncPart(deps, part); err != nil {
			return err
		}
		reportProgress(progress, have)
		return nil
	}
	if expectedSize < 0 && have > 0 {
		// An unknown-length artifact can be resumed only when the bytes already
		// present are the complete pinned object. Otherwise start over.
		err := verifyPart(ctx, part, maxSize, want)
		if err == nil {
			if err := syncPart(deps, part); err != nil {
				return err
			}
			reportProgress(progress, have)
			return nil
		}
		if errors.Is(err, errCanceled) {
			return err
		}
		if err := removePart(part); err != nil {
			return codeError(CodeDownloadFailed)
		}
		have = 0
	}

	size, err := transfer(ctx, deps, url, part, have, expectedSize, maxSize, progress)
	if err != nil {
		return err
	}
	if expectedSize >= 0 && size != expectedSize {
		_ = removePart(part)
		return codeError(CodeDownloadCorrupt)
	}
	if err := verifyPart(ctx, part, maxSize, want); err != nil {
		return err
	}
	reportProgress(progress, size)
	return nil
}

func reportProgress(progress func(int64), n int64) {
	if progress != nil {
		progress(n)
	}
}

// syncPart flushes a part that was completed and verified by an earlier run.
// transfer flushes the bytes it writes itself, but a complete resumed part was
// never synced by this process: publishing it by name before a successful fsync
// could make a rename durable over lost contents.
func syncPart(deps InstallDeps, part string) error {
	f, err := os.OpenFile(part, os.O_WRONLY, 0)
	if err != nil {
		return codeError(CodeDiskFull)
	}
	if err := deps.sync(f); err != nil {
		_ = f.Close()
		return codeError(CodeDiskFull)
	}
	if err := f.Close(); err != nil {
		return codeError(CodeDiskFull)
	}
	return nil
}

// resumePoint validates an existing part before it is trusted for a Range
// request. A part that is not a private regular file, or is larger than the
// pinned object, is discarded rather than resumed.
func resumePoint(part string, expectedSize, maxSize int64) (int64, error) {
	info, err := os.Lstat(part)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, codeError(CodeDownloadFailed)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		_ = removePart(part)
		return 0, nil
	}
	if err := platform.VerifyPrivateFile(part); err != nil {
		_ = removePart(part)
		return 0, nil
	}
	have := info.Size()
	if have < 0 || (expectedSize >= 0 && have > expectedSize) || have > maxSize {
		_ = removePart(part)
		return 0, nil
	}
	return have, nil
}

// transfer appends one response to part. It enforces response-header and
// no-progress deadlines, rejects an invalid Content-Range, follows only bounded
// credential-free HTTPS redirects, and never lets a response write past the
// pinned bound.
func transfer(ctx context.Context, deps InstallDeps, url, part string, from, expectedSize, maxSize int64, progress func(int64)) (int64, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var headerTimedOut atomic.Bool
	headerTimer := time.AfterFunc(deps.headerTimeout(), func() {
		headerTimedOut.Store(true)
		cancel()
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		headerTimer.Stop()
		return from, codeError(CodeDownloadFailed)
	}
	if from > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(from, 10)+"-")
	}
	// No compression: the download's own bytes and digest are what is checked.
	req.Header.Set("Accept-Encoding", "identity")

	res, err := downloadClient(deps).Do(req)
	headerTimer.Stop()
	if err != nil {
		if headerTimedOut.Load() {
			return from, codeError(CodeTimeout)
		}
		if ctx.Err() != nil {
			return from, errCanceled
		}
		return from, codeError(CodeDownloadFailed)
	}
	defer res.Body.Close()
	if headerTimedOut.Load() {
		return from, codeError(CodeTimeout)
	}

	appendMode := false
	limit := expectedSize
	switch res.StatusCode {
	case http.StatusPartialContent:
		if from <= 0 {
			from = 0
		} else {
			appendMode = true
		}
		total, rangeErr := checkContentRange(res.Header.Get("Content-Range"), from, expectedSize, maxSize)
		if rangeErr != nil {
			_ = removePart(part)
			return from, rangeErr
		}
		limit = total
	case http.StatusOK:
		// A server may ignore Range and send the whole object. Writing from
		// zero is the only safe interpretation.
		from = 0
		if expectedSize >= 0 {
			limit = expectedSize
		} else {
			limit = maxSize
		}
		if res.ContentLength >= 0 && res.ContentLength > limit {
			_ = removePart(part)
			return from, codeError(CodeDownloadCorrupt)
		}
	case http.StatusRequestedRangeNotSatisfiable:
		_ = removePart(part)
		return from, codeError(CodeDownloadFailed)
	default:
		return from, codeError(CodeDownloadFailed)
	}

	out, err := openDownloadPart(part, appendMode)
	if err != nil {
		if errors.Is(err, errPartIdentity) {
			_ = removePart(part)
			return from, codeError(CodeDownloadCorrupt)
		}
		return from, codeError(CodeDownloadFailed)
	}

	var stalled atomic.Bool
	stallTimer := time.AfterFunc(deps.stallTimeout(), func() {
		stalled.Store(true)
		cancel()
	})
	defer stallTimer.Stop()

	buf := make([]byte, maxArtifactReadBytes)
	n := from
	for {
		k, readErr := res.Body.Read(buf)
		if k > 0 {
			stallTimer.Reset(deps.stallTimeout())
			if n+int64(k) > limit {
				_ = out.Close()
				_ = removePart(part)
				return n, codeError(CodeDownloadCorrupt)
			}
			written := 0
			for written < k {
				m, writeErr := deps.write(out, buf[written:k])
				if writeErr != nil || m <= 0 || m > k-written {
					_ = out.Close()
					return n, codeError(CodeDiskFull)
				}
				written += m
			}
			n += int64(k)
			reportProgress(progress, n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = out.Close()
			if stalled.Load() {
				return n, codeError(CodeTimeout)
			}
			if ctx.Err() != nil {
				return n, errCanceled
			}
			return n, codeError(CodeDownloadFailed)
		}
	}
	if err := deps.sync(out); err != nil {
		// A part whose bytes are not durable must not be closed as if it were:
		// it could later be published by name while its contents are lost.
		_ = out.Close()
		return n, codeError(CodeDiskFull)
	}
	if err := out.Close(); err != nil {
		return n, codeError(CodeDiskFull)
	}
	if res.StatusCode == http.StatusPartialContent && n != limit {
		_ = removePart(part)
		return n, codeError(CodeDownloadCorrupt)
	}
	if expectedSize >= 0 && n != expectedSize {
		_ = removePart(part)
		return n, codeError(CodeDownloadCorrupt)
	}
	return n, nil
}

// checkContentRange requires the response to continue exactly at from and to
// describe the same fixed object, rather than accepting a plausible header.
func checkContentRange(value string, from, expectedSize, maxSize int64) (int64, error) {
	const prefix = "bytes "
	if !strings.HasPrefix(value, prefix) {
		return 0, codeError(CodeDownloadCorrupt)
	}
	rest := strings.TrimPrefix(value, prefix)
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash == len(rest)-1 {
		return 0, codeError(CodeDownloadCorrupt)
	}
	span, totalText := rest[:slash], rest[slash+1:]
	dash := strings.IndexByte(span, '-')
	if dash <= 0 || dash == len(span)-1 {
		return 0, codeError(CodeDownloadCorrupt)
	}
	start, err := strconv.ParseInt(span[:dash], 10, 64)
	if err != nil {
		return 0, codeError(CodeDownloadCorrupt)
	}
	end, err := strconv.ParseInt(span[dash+1:], 10, 64)
	if err != nil {
		return 0, codeError(CodeDownloadCorrupt)
	}
	total, err := strconv.ParseInt(totalText, 10, 64)
	if err != nil {
		return 0, codeError(CodeDownloadCorrupt)
	}
	if start != from || end < start || end >= total || total <= 0 {
		return 0, codeError(CodeDownloadCorrupt)
	}
	if expectedSize >= 0 && total != expectedSize {
		return 0, codeError(CodeDownloadCorrupt)
	}
	if total > maxSize {
		return 0, codeError(CodeDownloadCorrupt)
	}
	return total, nil
}

var errPartIdentity = errors.New("privacy model part identity changed")

// openDownloadPart opens a verified private part for append, or replaces it
// with a freshly created private file for a whole-body response. The file mode
// is never loosened by a server response.
func openDownloadPart(part string, appendMode bool) (*os.File, error) {
	if appendMode {
		if err := platform.VerifyPrivateFile(part); err != nil {
			return nil, errPartIdentity
		}
		return os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0)
	}
	if _, err := os.Lstat(part); err == nil {
		if err := platform.VerifyPrivateFile(part); err == nil {
			return os.OpenFile(part, os.O_WRONLY|os.O_TRUNC, 0)
		}
		if err := removePart(part); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	f, err := platform.CreatePrivateTemp(filepath.Dir(part), ".download-*")
	if err != nil {
		return nil, err
	}
	temp := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(temp)
		return nil, err
	}
	if err := os.Rename(temp, part); err != nil {
		_ = os.Remove(temp)
		return nil, err
	}
	return os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0)
}

func removePart(part string) error {
	err := os.Remove(part)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// verifyPart proves the part is a private regular file no larger than maxSize
// and has exactly the wanted digest. A mismatch discards the part so the next
// attempt starts from zero.
func verifyPart(ctx context.Context, part string, maxSize int64, want string) error {
	digest, _, _, err := hashPrivateFile(ctx, part, maxSize, false)
	if err != nil {
		if errors.Is(err, errCanceled) {
			return errCanceled
		}
		_ = removePart(part)
		return codeError(CodeDownloadCorrupt)
	}
	if !strings.EqualFold(digest, want) {
		_ = removePart(part)
		return codeError(CodeDownloadCorrupt)
	}
	return nil
}
