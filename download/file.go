package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	safefs "github.com/Rethunk-Tech/go-safefs"

	"github.com/Rethunk-Tech/go-httpkit"
)

// File streams url into dest. A partial dest with its sidecar is resumed with Range and If-Range when the server
// and the recorded validators allow; anything else starts over, as does a partial of a body the transport decoded
// from gzip. Redirects follow httpkit.NoDowngrade. A nil hc
// means a client with no total timeout, so a healthy slow download is never cut off; Options.Idle (default on) ends a
// stalled one. A caller that sets Idle negative should pass a client with its own Timeout or cancel ctx.
//
// A body over opts.Limit fails with an error matching safefs.ErrTooLarge, any status other than 200, 206, 401, 403,
// 410 or 416 with a *httpkit.StatusError. A network error, stall or cancel keeps the partial for the next call; a
// size or checksum mismatch removes it.
func File(ctx context.Context, hc *http.Client, url, dest string, opts Options) error {
	if opts.Limit <= 0 {
		return errNoLimit
	}
	if hc == nil {
		hc = defaultFileClient()
	}
	x := &transfer{hc: httpkit.WithRedirect(hc, httpkit.NoDowngrade), url: url, dest: dest, opts: opts}
	if opts.Authorize != nil {
		x.hc = httpkit.WithRedirect(x.hc, dropAuthorized(opts.Authorize))
	}
	for range restarts + 1 {
		retry, err := x.once(ctx)
		for errors.Is(err, errNeedMore) {
			retry, err = x.once(ctx)
		}
		if !retry {
			if err == nil {
				// A finished file must not be taken for a verified partial by a later call.
				_ = safefs.Remove(Sidecar(dest))
			}
			return err
		}
		Remove(dest)
	}
	return ErrNoResume
}

// defaultFileClient has no Timeout: Options.Idle catches stalls, and a total limit would fail slow but healthy downloads.
func defaultFileClient() *http.Client { return &http.Client{} }

// errNeedMore is a 206 whose Content-Range total is unknown: the slice is on disk and another Range may follow.
var errNeedMore = errors.New("download: more ranges remain")

// errRangeComplete is a 416 after bytes were written under an unknown total: dest already holds the object.
var errRangeComplete = errors.New("download: the unknown-total range is complete")

// transfer is one File call; once runs an attempt, which prepare, accept and write divide between them.
type transfer struct {
	hc        *http.Client
	url, dest string
	opts      Options

	meta     sidecar
	sameURL  bool  // The sidecar was written for this URL (or for none).
	offset   int64 // Bytes of the partial the request continues from.
	rangeLen int64 // Bytes the accepted 206 promised; 0 for a whole-body answer.
}

// reset drops the partial and what was recorded about it.
func (x *transfer) reset() {
	Remove(x.dest)
	x.offset = 0
	x.meta = sidecar{URL: x.url}
}

// once makes one request. retry means the answer cannot be resumed from and the caller should start over.
func (x *transfer) once(ctx context.Context) (retry bool, err error) {
	if finished, err := x.prepare(); finished {
		return false, err
	}
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, x.url, nil)
	if err != nil {
		return false, fmt.Errorf("build the download request: %w", httpkit.RedactError(err))
	}
	if x.offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", x.offset))
		if v := x.meta.ifRange(); v != "" && x.sameURL {
			req.Header.Set("If-Range", v)
		}
	}
	if x.opts.Authorize != nil {
		x.opts.Authorize(req)
	}
	// The idle limit covers the wait for the headers too: the default transport has no header timeout.
	stop := func() bool { return false }
	if idle := x.opts.idle(); idle > 0 {
		stop = time.AfterFunc(idle, func() { cancel(ErrIdle) }).Stop
	}
	resp, err := x.hc.Do(req)
	stop()
	if err != nil {
		if errors.Is(context.Cause(reqCtx), ErrIdle) {
			return false, ErrIdle
		}
		return false, httpkit.RedactError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if x.opts.Check != nil {
		if err := x.opts.Check(resp); err != nil {
			return false, err
		}
	}
	if retry, err := x.accept(resp); retry || err != nil {
		if errors.Is(err, errRangeComplete) {
			return false, verify(x.dest, x.meta, x.opts.Digest)
		}
		return retry, err
	}
	return false, x.write(ctx, reqCtx, cancel, resp)
}

// prepare reads the sidecar and decides what to continue from. finished means there is nothing to request: the
// partial is already the whole file, and err is its verification.
func (x *transfer) prepare() (finished bool, err error) {
	x.meta = loadSidecar(x.dest)
	// A new address (another CDN, a fresh signed link) serves the same file under its own validators, so only the
	// size and the final checks vouch for it then.
	x.sameURL = x.meta.URL == "" || x.meta.URL == x.url
	if x.meta.URL == "" {
		x.meta.URL = x.url
	}
	x.offset = 0
	if st, err := safefs.Stat(x.dest); err == nil {
		x.offset = st.Size()
	}
	switch {
	case x.offset > x.opts.Limit:
		x.reset() // Written under a larger limit; the bound is checked against what is on disk too.
	case x.offset > 0 && x.meta.ExpectedSize == 0 && (!x.sameURL || x.meta.ifRange() == ""):
		x.reset() // Nothing vouches for these bytes.
	case x.meta.ExpectedSize > 0 && x.offset > x.meta.ExpectedSize:
		x.reset()
	case x.meta.ExpectedSize > 0 && x.offset == x.meta.ExpectedSize:
		return true, verify(x.dest, x.meta, x.opts.Digest)
	}
	return false, nil
}

// accept applies the status and the validators to the plan. retry means the answer cannot be continued from.
func (x *transfer) accept(resp *http.Response) (retry bool, err error) {
	if retry, err := x.status(resp); retry || err != nil {
		return retry, err
	}
	if x.validators(resp) {
		return true, nil
	}
	// A slice of an unknown total that no validator vouches for is dropped before the next request.
	if resp.StatusCode == http.StatusPartialContent && x.meta.ExpectedSize == 0 && x.meta.ifRange() == "" {
		return true, nil
	}
	x.meta.URL = x.url
	if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
		x.meta.ExpectedSize = resp.ContentLength
	}
	if x.meta.ExpectedSize > x.opts.Limit || resp.ContentLength > x.opts.Limit {
		return false, x.tooLarge()
	}
	return false, nil
}

func (x *transfer) tooLarge() error {
	return fmt.Errorf("%w: the file may hold %d bytes", safefs.ErrTooLarge, x.opts.Limit)
}

func (x *transfer) status(resp *http.Response) (retry bool, err error) {
	x.rangeLen = 0
	switch resp.StatusCode {
	case http.StatusOK:
		// Any 200 starts over: the old size and digests describe another body.
		if x.offset > 0 {
			Remove(x.dest)
			x.offset = 0
		}
		x.meta = sidecar{URL: x.url}
	case http.StatusPartialContent:
		start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		// A decoded body's Content-Range counts coded bytes, so it places nothing in dest.
		if !ok || start != x.offset || resp.Uncompressed {
			return true, nil
		}
		if x.meta.ExpectedSize > 0 && total > 0 && total != x.meta.ExpectedSize {
			return true, nil
		}
		if total > 0 {
			x.meta.ExpectedSize = total
		}
		x.rangeLen = end - start + 1
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		return false, ErrLinkExpired
	case http.StatusRequestedRangeNotSatisfiable:
		// A 416 may name the size ("bytes */N"), which must then be what is on disk.
		_, size, named := strings.Cut(resp.Header.Get("Content-Range"), "/")
		agrees := !named || size == "*" || size == strconv.FormatInt(x.offset, 10)
		if x.offset > 0 && x.meta.ExpectedSize == 0 && agrees {
			return false, errRangeComplete
		}
		return true, nil
	default:
		return false, &httpkit.StatusError{Code: resp.StatusCode, Status: resp.Status}
	}
	return false, nil
}

// validators records the response's validators and digests; stale reports a 206 whose validator differs from the
// one the partial was written under.
func (x *transfer) validators(resp *http.Response) (stale bool) {
	resumed := x.offset > 0 && resp.StatusCode == http.StatusPartialContent
	recorded := x.meta.ETag
	if etag := resp.Header.Get("ETag"); etag != "" {
		if x.sameURL && x.meta.ETag != "" && x.meta.ETag != etag && resumed {
			return true
		}
		x.meta.ETag = etag
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		if x.sameURL && recorded == "" && x.meta.LastModified != "" && x.meta.LastModified != lm && resumed {
			return true
		}
		x.meta.LastModified = lm
	}
	if h := hashFrom(resp.Header); h != "" {
		x.meta.Hash = h
	}
	// Content-MD5 covers the body as sent; the transport's gzip decoding means dest holds other bytes.
	if resp.StatusCode == http.StatusOK && !resp.Uncompressed {
		if v := strings.TrimSpace(resp.Header.Get("Content-MD5")); v != "" {
			x.meta.MD5 = v
		}
	}
	return false
}

// write copies the body onto dest, then checks its size and digests. The sidecar is written before the first byte,
// so a crash mid-body leaves a resumable pair.
func (x *transfer) write(ctx, reqCtx context.Context, cancel context.CancelCauseFunc, resp *http.Response) error {
	var f *os.File
	var err error
	// O_NONBLOCK: a dest swapped for a pipe after Stat must not block the open; the handle's type decides.
	if x.offset > 0 {
		f, err = safefs.OpenFile(x.dest, os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0o600)
	} else {
		f, err = safefs.OpenFile(x.dest, os.O_RDWR|os.O_CREATE|os.O_TRUNC|syscall.O_NONBLOCK, 0o666)
	}
	if err != nil {
		return fmt.Errorf("open the download: %w", err)
	}
	defer func() { _ = f.Close() }()
	if st, err := f.Stat(); err != nil {
		return fmt.Errorf("open the download: %w", err)
	} else if !st.Mode().IsRegular() {
		return fmt.Errorf("open the download: %w", safefs.ErrNotRegular)
	}
	// A body the transport decoded is at no offset the server knows. With no sidecar, the next call drops it.
	if resp.Uncompressed {
		if err := safefs.Remove(Sidecar(x.dest)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("drop the old sidecar: %w", err)
		}
	} else {
		saveSidecar(x.dest, x.meta)
	}

	var w io.Writer = f
	if x.opts.Progress != nil {
		w = &progressWriter{w: f, done: x.offset, total: x.meta.ExpectedSize, fn: x.opts.Progress}
	}
	var src io.Reader = resp.Body
	if idle := x.opts.idle(); idle > 0 {
		src = &idleBody{r: src, idle: idle, cancel: cancel}
	}
	bounded := src
	if x.rangeLen > 0 {
		// A 206 promises exactly its range, so the copy stops one byte past its end: that byte tells a longer
		// body, which is another object's bytes, from an exact one.
		bounded = io.LimitReader(src, x.rangeLen+1)
	}
	got, err := io.Copy(w, x.opts.Limiter.wrap(ctx, safefs.CapReader(bounded, x.opts.Limit-x.offset)))
	if err != nil {
		return x.copyFailed(ctx, reqCtx, err)
	}
	if x.rangeLen > 0 && got > x.rangeLen {
		Remove(x.dest)
		return fmt.Errorf("%w: the body runs past its range of %d bytes", ErrSize, x.rangeLen)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close the download: %w", err)
	}
	st, err := safefs.Stat(x.dest)
	if err != nil {
		return fmt.Errorf("measure the download: %w", err)
	}
	if x.meta.ExpectedSize > 0 && st.Size() != x.meta.ExpectedSize {
		Remove(x.dest)
		return fmt.Errorf("%w: %d bytes, not %d", ErrSize, st.Size(), x.meta.ExpectedSize)
	}
	if resp.StatusCode == http.StatusPartialContent && x.meta.ExpectedSize == 0 {
		if st.Size() == x.offset {
			// A 206 promises a non-empty range, so none of it arriving is a broken answer: asking again from
			// the same offset would only repeat it, and only a 416 proves the partial holds everything.
			return fmt.Errorf("%w: a range of %d bytes arrived with none", io.ErrUnexpectedEOF, x.rangeLen)
		}
		return errNeedMore
	}
	return verify(x.dest, x.meta, x.opts.Digest)
}

// copyFailed names why the body copy stopped. A cancel wins over whatever the transport reported, and a stall is
// read from the request's cancel cause because over HTTP/2 the body Read returns a bare context.Canceled.
func (x *transfer) copyFailed(ctx, reqCtx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, safefs.ErrTooLarge):
		return x.tooLarge()
	case errors.Is(context.Cause(reqCtx), ErrIdle):
		return ErrIdle
	}
	return fmt.Errorf("download %s: %w", httpkit.RedactURL(x.url), httpkit.RedactError(err))
}

// idleBody cancels the request when one Read blocks for idle. The timer runs only inside Read, so disk writes and
// progress callbacks never count as a stall.
type idleBody struct {
	r      io.Reader
	idle   time.Duration
	cancel context.CancelCauseFunc
}

func (b *idleBody) Read(p []byte) (int, error) {
	t := time.AfterFunc(b.idle, func() { b.cancel(ErrIdle) })
	defer t.Stop()
	return b.r.Read(p)
}

// dropAuthorized is a redirect policy that removes every header authorize sets from a request sent to another host.
// authorize runs on a bare request here, only to learn which headers it owns.
func dropAuthorized(authorize func(*http.Request)) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 || hostKey(req.URL) == hostKey(via[0].URL) {
			return nil
		}
		probe := &http.Request{Method: http.MethodGet, URL: via[0].URL, Header: http.Header{}}
		authorize(probe)
		for k := range req.Header {
			for owned := range probe.Header {
				if strings.EqualFold(k, owned) {
					delete(req.Header, k) // Header.Del would miss a key that is not canonical.
					break
				}
			}
		}
		return nil
	}
}

var defaultPort = map[string]string{"http": "80", "https": "443"}

// hostKey is u's host with ASCII letters lowered and the scheme's default port dropped, so two spellings of one
// host compare equal. Other letters are left as is: a stricter compare only strips or refuses more.
func hostKey(u *url.URL) string {
	port := u.Port()
	if port == defaultPort[u.Scheme] {
		port = ""
	}
	lower := func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}
	return net.JoinHostPort(strings.Map(lower, u.Hostname()), port)
}
