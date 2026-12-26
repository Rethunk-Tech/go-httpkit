package download

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	safefs "github.com/Rethunk-Tech/go-safefs"

	"github.com/Rethunk-Tech/go-httpkit"
)

const bigLimit = 1 << 20

func fetch(t *testing.T, srv *httptest.Server, dest string, opts Options) error {
	t.Helper()
	if opts.Limit == 0 {
		opts.Limit = bigLimit
	}
	return File(t.Context(), srv.Client(), srv.URL, dest, opts)
}

func TestFileRefusesABodyOverTheCap(t *testing.T) {
	t.Parallel()
	srv := bodyServer(t, "data", nil)
	dest := newDest(t)
	if err := fetch(t, srv, dest, Options{Limit: 3}); !errors.Is(err, safefs.ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if err := fetch(t, srv, dest, Options{Limit: -1}); err == nil {
		t.Fatal("a missing Limit must be refused")
	}
}

func TestFileResumesFromThePartialWithIfRange(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody, `"v1"`, &seen)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody[:10], sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: int64(len(resumeBody))})
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody || len(seen.get()) != 1 || seen.get()[0] != `bytes=10-|"v1"` {
		t.Fatalf("got %q requests %v", got, seen.get())
	}
}

func TestFileResumesAV038Sidecar(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody, `"v1"`, &seen)
	dest := newDest(t)
	fixture, err := os.ReadFile("testdata/sidecar.json")
	if err != nil {
		t.Fatal(err)
	}
	aimed := strings.ReplaceAll(string(fixture), "https://example.invalid/mod.zip", srv.URL)
	if err := safefs.WriteFile(Sidecar(dest), []byte(aimed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte(resumeBody[:10]), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Partial(dest); got != 10 {
		t.Fatalf("Partial = %d", got)
	}
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody || len(seen.get()) != 1 || seen.get()[0] != `bytes=10-|"v1"` {
		t.Fatalf("got %q requests %v", got, seen.get())
	}
}

func TestFileStartsOverWhenTheValidatorChanged(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody, `"v2"`, &seen)
	dest := newDest(t)
	seedPartial(t, dest, "STALEPARTI", sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: int64(len(resumeBody))})
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody {
		t.Fatalf("got %q", got)
	}
}

func TestFileStartsOverWhenTheServerIgnoresRange(t *testing.T) {
	t.Parallel()
	srv := bodyServer(t, resumeBody, nil)
	dest := newDest(t)
	seedPartial(t, dest, "STALEPARTI", sidecar{URL: srv.URL, ExpectedSize: int64(len(resumeBody)), LastModified: "x"})
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody {
		t.Fatalf("got %q", got)
	}
}

func TestFileResumesOnANewAddressOfTheSameSize(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody, `"other-cdn"`, &seen)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody[:10], sidecar{URL: "https://old.example/f", ETag: `"v1"`, ExpectedSize: int64(len(resumeBody))})
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody || len(seen.get()) != 1 || seen.get()[0] != "bytes=10-|" {
		t.Fatalf("got %q requests %v", got, seen.get())
	}
}

func TestFileStartsOverWhenTheTotalChanged(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody+"MORE", `"v1"`, &seen)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody[:10], sidecar{URL: "https://old.example/f", ExpectedSize: int64(len(resumeBody))})
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody+"MORE" {
		t.Fatalf("got %q", got)
	}
}

func TestFileDropsAPartialNothingVouchesFor(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody, `"v1"`, &seen)
	dest := newDest(t)
	if err := os.WriteFile(dest, []byte("unknown"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != resumeBody || seen.get()[0] != "|" {
		t.Fatalf("got %q requests %v", got, seen.get())
	}
}

func TestFileVerifiesAPartialThatIsAlreadyComplete(t *testing.T) {
	t.Parallel()
	var seen requests
	srv := rangeServer(t, resumeBody, `"v1"`, &seen)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody, sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: int64(len(resumeBody)), Hash: "sha256:" + strings.Repeat("0", 64)})
	if err := fetch(t, srv, dest, Options{}); !errors.Is(err, ErrChecksum) {
		t.Fatalf("err = %v", err)
	}
	if len(seen.get()) != 0 {
		t.Fatalf("a complete partial asked the server again: %v", seen.get())
	}
}

// A 200 describes a new body: what the sidecar recorded about the old one must not survive it.
func TestFileForgetsTheOldSizeWhenTheServerAnswers200(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush() // Chunked: no Content-Length.
		_, _ = w.Write([]byte(resumeBody + "-changed"))
	}))
	t.Cleanup(srv.Close)
	for _, partial := range []string{"STALEPARTI", ""} {
		dest := newDest(t)
		if partial != "" {
			seedPartial(t, dest, partial, sidecar{URL: srv.URL, ExpectedSize: int64(len(resumeBody))})
		} else {
			saveSidecar(dest, sidecar{URL: srv.URL, ExpectedSize: int64(len(resumeBody))})
		}
		if err := fetch(t, srv, dest, Options{}); err != nil {
			t.Fatalf("partial %q: %v", partial, err)
		}
		if got := readFile(t, dest); got != resumeBody+"-changed" {
			t.Fatalf("got %q", got)
		}
	}
}

func TestFileGivesUpOnALoopingPartialRange(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Range", "bytes 1-9/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	seedPartial(t, dest, "PARTIAL!!", sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: 10})
	if err := fetch(t, srv, dest, Options{}); !errors.Is(err, ErrNoResume) {
		t.Fatalf("err = %v", err)
	}
	if got := n.Load(); got != restarts+1 {
		t.Fatalf("requests = %d, want %d", got, restarts+1)
	}
}

func TestFileRestartsOnARangeThatIsNotAnInterval(t *testing.T) {
	t.Parallel()
	for _, cr := range []string{"bytes 10-5/20", "bytes 10-19/15"} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 && r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", cr)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte(resumeBody[10:]))
				return
			}
			_, _ = w.Write([]byte(resumeBody))
		}))
		dest := newDest(t)
		seedPartial(t, dest, resumeBody[:10], sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: int64(len(resumeBody))})
		err := File(t.Context(), srv.Client(), srv.URL, dest, Options{Limit: bigLimit})
		srv.Close()
		if err != nil || readFile(t, dest) != resumeBody {
			t.Fatalf("%s: %v %q", cr, err, readFile(t, dest))
		}
	}
}

func TestFileVerifiesChecksums(t *testing.T) {
	t.Parallel()
	sha := sha256.Sum256([]byte(resumeBody))
	sum := md5.Sum([]byte(resumeBody))
	b64 := base64.StdEncoding.EncodeToString
	for _, c := range []struct {
		name    string
		header  map[string]string
		wantErr string
	}{
		{"sha256 matches", map[string]string{"X-Checksum-Sha256": hex.EncodeToString(sha[:])}, ""},
		{"sha256 differs", map[string]string{"X-Checksum-Sha256": strings.Repeat("0", 64)}, "sha256"},
		{"md5 matches", map[string]string{"Content-MD5": b64(sum[:])}, ""},
		{"md5 differs", map[string]string{"Content-MD5": b64(make([]byte, md5.Size))}, "Content-MD5"},
		{"md5 is not base64", map[string]string{"Content-MD5": "!!"}, "Content-MD5"},
		{"none announced", nil, ""},
	} {
		srv := bodyServer(t, resumeBody, c.header)
		dest := newDest(t)
		err := fetch(t, srv, dest, Options{})
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrChecksum) || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if _, stat := os.Stat(dest); !os.IsNotExist(stat) {
			t.Errorf("%s: a corrupt file stayed on disk", c.name)
		}
		if _, stat := os.Stat(Sidecar(dest)); !os.IsNotExist(stat) {
			t.Errorf("%s: its sidecar stayed", c.name)
		}
	}
}

func TestFileFailsOnTheWrongSize(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-4/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abcde"))
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	if err := fetch(t, srv, dest, Options{}); !errors.Is(err, ErrSize) {
		t.Fatalf("err = %v", err)
	}
	if Partial(dest) != 0 {
		t.Fatal("a wrong-sized file stayed on disk")
	}
}

// A 206 promises exactly the bytes of its range: a body past the end is another file's bytes and must not finish dest.
func TestFileRefusesABodyPastTheRangeItAskedFor(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", "bytes 10-14/20")
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, resumeBody[10:])
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody[:10], sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: int64(len(resumeBody))})
	if err := fetch(t, srv, dest, Options{Idle: -1}); err == nil {
		t.Fatal("a ten-byte body for a five-byte range finished the file")
	}
	if Partial(dest) != 0 {
		t.Fatalf("the bytes past the range stayed on disk: %d", Partial(dest))
	}
}

// An empty 206 whose range is not empty proves nothing: with no total, only a 416 says the object is complete.
func TestFileRefusesAnEmpty206ThatPromisesMore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, contentRange, prefix string
	}{
		{"whole object", "bytes 0-99/*", ""},
		{"resumed", "bytes 10-19/*", resumeBody[:10]},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Content-Range", c.contentRange)
				w.Header().Set("Content-Length", "0")
				w.WriteHeader(http.StatusPartialContent)
			}))
			t.Cleanup(srv.Close)
			dest := newDest(t)
			if c.prefix != "" {
				seedPartial(t, dest, c.prefix, sidecar{URL: srv.URL, ETag: `"v1"`})
			}
			if err := fetch(t, srv, dest, Options{Idle: -1}); err == nil {
				t.Fatalf("an empty 206 for %s finished the file", c.contentRange)
			}
			if c.prefix != "" && readFile(t, dest) != c.prefix {
				t.Fatalf("an empty 206 rewrote the partial of %s", c.contentRange)
			}
		})
	}
}

func TestFileStatuses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		code int
		want error
	}{
		{http.StatusUnauthorized, ErrLinkExpired},
		{http.StatusForbidden, ErrLinkExpired},
		{http.StatusGone, ErrLinkExpired},
		{http.StatusNotFound, httpkit.ErrNotFound},
		{http.StatusBadGateway, nil},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(c.code) }))
		err := fetch(t, srv, newDest(t), Options{})
		srv.Close()
		var se *httpkit.StatusError
		switch {
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%d: err = %v", c.code, err)
		case c.want == nil && (!errors.As(err, &se) || se.Code != c.code):
			t.Errorf("%d: err = %v", c.code, err)
		}
	}
}

func TestFileCheckSeesTheResponseFirstAndAuthorizeEveryRequest(t *testing.T) {
	t.Parallel()
	var auth atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "token" {
			auth.Add(1)
		}
		w.Header().Set("X-Limit", "yes")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	limited := errors.New("host's own limit")
	err := fetch(t, srv, newDest(t), Options{
		Authorize: func(r *http.Request) { r.Header.Set("Authorization", "token") },
		Check: func(r *http.Response) error {
			if r.Header.Get("X-Limit") == "yes" {
				return limited
			}
			return nil
		},
	})
	if !errors.Is(err, limited) || auth.Load() != 1 {
		t.Fatalf("err = %v, authorized %d", err, auth.Load())
	}
}

func TestFileReportsProgress(t *testing.T) {
	t.Parallel()
	srv := bodyServer(t, resumeBody, nil)
	var done, total int64
	err := fetch(t, srv, newDest(t), Options{Progress: func(d, tot int64) { done, total = d, tot }})
	if err != nil || done != int64(len(resumeBody)) || total != int64(len(resumeBody)) {
		t.Fatalf("err %v, progress %d/%d", err, done, total)
	}
}

func TestFileRefusesAnHTTPSDowngrade(t *testing.T) {
	t.Parallel()
	plain := bodyServer(t, "secret", nil)
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL, http.StatusFound)
	}))
	t.Cleanup(tls.Close)
	err := File(t.Context(), tls.Client(), tls.URL, newDest(t), Options{Limit: bigLimit})
	if err == nil || !strings.Contains(err.Error(), "refusing a redirect") {
		t.Fatalf("err = %v", err)
	}
}

func TestFileDoesNotTreatAShortUnknownTotal206AsComplete(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", "bytes 10-14/*")
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "abcde")
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody[:10], sidecar{URL: srv.URL, ETag: `"v1"`})
	err := fetch(t, srv, dest, Options{Idle: -1})
	st, statErr := os.Stat(dest)
	if err == nil && statErr == nil && st.Size() == 15 {
		t.Fatal("File succeeded with a 15-byte dest")
	}
}

func TestFileDoesNotApplyAPartialContentMD5ToTheFinishedFile(t *testing.T) {
	t.Parallel()
	prefix, tail := resumeBody[:10], resumeBody[10:]
	sum := md5.Sum([]byte(tail))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
		w.Header().Set("Content-Range", "bytes 10-19/20")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, tail)
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	seedPartial(t, dest, prefix, sidecar{URL: srv.URL, ETag: `"v1"`, ExpectedSize: int64(len(resumeBody))})
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatalf("err = %v", err)
	}
	if readFile(t, dest) != resumeBody {
		t.Fatal("dest is not the full body")
	}
}

func TestFileIgnoresAContentMD5OfTheGzipCodedBody(t *testing.T) {
	t.Parallel()
	var coded bytes.Buffer
	zw := gzip.NewWriter(&coded)
	_, _ = io.WriteString(zw, resumeBody)
	_ = zw.Close()
	sum := md5.Sum(coded.Bytes())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			t.Error("the transport did not ask for gzip, so this test proves nothing")
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
		_, _ = w.Write(coded.Bytes())
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatalf("err = %v", err)
	}
	if readFile(t, dest) != resumeBody {
		t.Fatal("dest is not the decoded body")
	}
}

// The transport decodes a gzip answer, so what lands on disk is at no offset of the coded bytes a Range asks for.
func TestFileNeverResumesABodyTheTransportDecoded(t *testing.T) {
	t.Parallel()
	var plain bytes.Buffer
	for i := range 20_000 {
		fmt.Fprintf(&plain, "%d,", i*7919%1000)
	}
	var coded bytes.Buffer
	zw := gzip.NewWriter(&coded)
	_, _ = zw.Write(plain.Bytes())
	_ = zw.Close()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("ETag", `"v1"`)
		var off int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &off); err == nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, coded.Len()-1, coded.Len()))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(coded.Bytes()[off:])
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(coded.Len()))
		if n.Add(1) == 1 {
			_, _ = w.Write(coded.Bytes()[:coded.Len()/8])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(coded.Bytes())
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	if err := fetch(t, srv, dest, Options{}); err == nil || readFile(t, dest) == "" {
		t.Fatalf("the dropped call must fail and leave decoded bytes: %v", err)
	}
	if err := fetch(t, srv, dest, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dest); got != plain.String() {
		t.Fatalf("dest holds %d bytes, not the %d of the object", len(got), plain.Len())
	}
}

// Its Content-Range counts coded bytes too, so a decoded 206 nobody asked for is no slice of the file.
func TestFileRefusesADecoded206(t *testing.T) {
	t.Parallel()
	var coded bytes.Buffer
	zw := gzip.NewWriter(&coded)
	_, _ = io.WriteString(zw, resumeBody)
	_ = zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/*", coded.Len()-1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(coded.Bytes())
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := File(ctx, srv.Client(), srv.URL, newDest(t), Options{Limit: bigLimit})
	if !errors.Is(err, ErrNoResume) {
		t.Fatalf("err = %v", err)
	}
}

// With no total and no validator the next request drops the slice, so it must count as a restart.
func TestFileBoundsAnUnaskedUnknownTotal206WithNoValidator(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-4/*")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "abcde")
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := File(ctx, srv.Client(), srv.URL, newDest(t), Options{Limit: bigLimit}); !errors.Is(err, ErrNoResume) {
		t.Fatalf("err = %v", err)
	}
}

func TestFileStartsOverWhenA416NamesAnotherSize(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes */20")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		_, _ = io.WriteString(w, resumeBody)
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	seedPartial(t, dest, resumeBody[:10], sidecar{URL: srv.URL, ETag: `"v1"`})
	if err := fetch(t, srv, dest, Options{}); err != nil || readFile(t, dest) != resumeBody {
		t.Fatalf("err = %v, dest %q", err, readFile(t, dest))
	}
}

// A sidecar holding only Last-Modified is checked by it, even when the 206 brings an ETag for the first time.
func TestFileStartsOverWhenA206ChangesLastModifiedAndAddsAnETag(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v2"`)
		w.Header().Set("Last-Modified", "Tue, 02 Jan 2024 00:00:00 GMT")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 10-19/20")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, resumeBody[10:])
			return
		}
		_, _ = io.WriteString(w, resumeBody)
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	seedPartial(t, dest, "STALEPARTI", sidecar{URL: srv.URL, LastModified: "Mon, 01 Jan 2024 00:00:00 GMT", ExpectedSize: 20})
	if err := fetch(t, srv, dest, Options{}); err != nil || readFile(t, dest) != resumeBody {
		t.Fatalf("err = %v, dest %q", err, readFile(t, dest))
	}
}

func TestFileCancelKeepsThePartial(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("part"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	time.AfterFunc(100*time.Millisecond, cancel)
	err := File(ctx, srv.Client(), srv.URL, dest, Options{Limit: bigLimit, Idle: -1})
	if !errors.Is(err, context.Canceled) || Partial(dest) != 4 {
		t.Fatalf("err = %v, partial %d", err, Partial(dest))
	}
	Remove(dest)
	if Partial(dest) != 0 {
		t.Fatal("Remove left the pair")
	}
}

func TestFileRedactsCredentialsInAMalformedURL(t *testing.T) {
	t.Parallel()
	err := File(t.Context(), nil, "https://[::1/x?api_key=SECRET", newDest(t), Options{Limit: 1})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error leaks the query: %v", err)
	}
}

func TestFileDropsWhatAuthorizeSetOnARedirectToAnotherHost(t *testing.T) {
	var got http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, "body")
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	err := File(t.Context(), nil, origin.URL, filepath.Join(t.TempDir(), "f"), Options{
		Limit:     1 << 10,
		Authorize: func(r *http.Request) { r.Header.Set("X-Customer", "c"); r.Header["x-tenant"] = []string{"t"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Get("X-Customer") != "" || got.Get("X-Tenant") != "" {
		t.Fatalf("Authorize's header crossed hosts: %v", got)
	}
}

// A finished download must not leave a sidecar that makes the next call treat the old bytes as verified.
func TestFileFetchesAgainAfterASuccessfulDownload(t *testing.T) {
	t.Parallel()
	var body atomic.Pointer[string]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, *body.Load())
	}))
	t.Cleanup(srv.Close)
	dest := newDest(t)
	for _, want := range []string{"first body 0123456789", "second body, changed"} {
		body.Store(&want)
		if err := fetch(t, srv, dest, Options{}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, dest); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if _, err := os.Stat(Sidecar(dest)); !os.IsNotExist(err) {
			t.Fatalf("the sidecar survived a success: %v", err)
		}
	}
}
