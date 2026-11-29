package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

type fileFixture struct {
	t        *testing.T
	c        *Controller
	source   *httptest.Server
	released atomic.Int32
	beats    atomic.Int32
	resolved atomic.Int32
	mode     atomic.Value
}

func newFileFixture(t *testing.T, config Config) *fileFixture {
	t.Helper()
	f := &fileFixture{t: t}
	f.source = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") == "bytes=4-8" {
			w.Header().Set("Content-Range", "bytes 4-8/20")
			w.WriteHeader(206)
			io.WriteString(w, "video")
			return
		}
		io.WriteString(w, "complete-movie")
	}))
	t.Cleanup(f.source.Close)
	config.Prefix, config.Root = "/test", t.TempDir()
	if config.FileAllowed == nil {
		config.FileAllowed = func(channel string) bool { return channel == "movie-1" }
	}
	config.Resolve = func(ctx context.Context, channel, owner, id string) (Input, error) {
		f.resolved.Add(1)
		f.mode.Store(Mode(ctx))
		if channel != "movie-1" || owner != "1:profile" || !strings.HasPrefix(id, "media-") {
			t.Errorf("invalid resolver identity %q %q %q", channel, owner, id)
		}
		return Input{URL: f.source.URL + "/movie.mp4?password=private", Container: "mp4", Client: http.DefaultClient, Release: func() { f.released.Add(1) }, Heartbeat: func() error { f.beats.Add(1); return nil }}, nil
	}
	f.c = New(config)
	t.Cleanup(f.c.Close)
	return f
}

func (f *fileFixture) call(user, path, method, body string, headers ...string) *pluginv1.HandleHTTPResponse {
	f.t.Helper()
	u, _ := url.Parse(path)
	values := map[string]any{}
	for key := range u.Query() {
		values[key] = u.Query().Get(key)
	}
	query, _ := structpb.NewStruct(values)
	h := map[string]string{"X-Silo-User-Id": user, "X-Silo-Profile-Id": "profile"}
	for i := 0; i+1 < len(headers); i += 2 {
		h[headers[i]] = headers[i+1]
	}
	return f.c.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Path: u.Path, Method: method, Body: []byte(body), Query: query, Headers: h})
}

type fileSession struct {
	ID, Path, Mode, State string
}

func (f *fileFixture) start(user string) fileSession {
	f.t.Helper()
	r := f.call(user, "/test/api/media/start", "POST", `{"channelId":"movie-1","mode":"file"}`)
	if r.GetStatusCode() != 202 {
		f.t.Fatalf("start: %d %s", r.GetStatusCode(), r.GetBody())
	}
	var s struct {
		ID    string `json:"sessionId"`
		Path  string `json:"path"`
		Mode  string `json:"mode"`
		State string `json:"state"`
	}
	json.Unmarshal(r.GetBody(), &s)
	return fileSession{ID: s.ID, Path: s.Path, Mode: s.Mode, State: s.State}
}

func fetch(t *testing.T, method, target, byteRange string) (*http.Response, string) {
	t.Helper()
	request, _ := http.NewRequest(method, target, nil)
	if byteRange != "" {
		request.Header.Set("Range", byteRange)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func TestFileModeServesSeekableMediaWithoutExposingTheSource(t *testing.T) {
	f := newFileFixture(t, Config{})
	s := f.start("1")
	if s.Mode != "file" || s.State != "ready" || s.Path != "/test/relay/media?session_id="+s.ID+"&resource=input" {
		t.Fatalf("session: %+v", s)
	}
	if strings.Contains(s.Path, "private") || strings.Contains(s.Path, f.source.URL) {
		t.Fatal("source URL reached the browser")
	}
	r := f.call("1", s.Path, "GET", "")
	target := r.Headers["X-Silo-Relay-URL"]
	if r.GetStatusCode() != 200 || target == "" {
		t.Fatalf("relay route: %d %v", r.GetStatusCode(), r.Headers)
	}
	response, body := fetch(t, "GET", target, "bytes=4-8")
	if response.StatusCode != 206 || body != "video" || response.Header.Get("Content-Range") != "bytes 4-8/20" || response.Header.Get("Content-Type") != "video/mp4" {
		t.Fatalf("range: %d %q %v", response.StatusCode, body, response.Header)
	}
	// A whole-file request after the ranged one: the session was not consumed.
	if _, body = fetch(t, "GET", target, ""); body != "complete-movie" {
		t.Fatalf("second request: %q", body)
	}
	// HEAD is accepted for file sessions on the plugin route.
	if h := f.call("1", s.Path, "HEAD", ""); h.GetStatusCode() != 200 || h.Headers["X-Silo-Relay-URL"] == "" {
		t.Fatalf("HEAD: %d", h.GetStatusCode())
	}
	if r := f.call("1", s.Path, "POST", ""); r.GetStatusCode() != 405 {
		t.Fatalf("POST: %d", r.GetStatusCode())
	}
	if r := f.call("1", "/test/relay/media?session_id="+s.ID+"&resource=other", "GET", ""); r.GetStatusCode() != 404 {
		t.Fatalf("unknown resource: %d", r.GetStatusCode())
	}
}

func TestFileModeHeartbeatsOnStatusAndReleasesOnceOnStop(t *testing.T) {
	f := newFileFixture(t, Config{})
	s := f.start("1")
	r := f.call("1", "/test/api/media/status?session_id="+s.ID, "GET", "")
	if r.GetStatusCode() != 200 || f.beats.Load() != 1 {
		t.Fatalf("status: %d, heartbeats %d", r.GetStatusCode(), f.beats.Load())
	}
	stop := `{"sessionId":"` + s.ID + `"}`
	f.call("1", "/test/api/media/stop", "POST", stop)
	f.call("1", "/test/api/media/stop", "POST", stop)
	if f.released.Load() != 1 {
		t.Fatalf("release count %d", f.released.Load())
	}
	for _, method := range []string{"GET", "HEAD"} {
		if r := f.call("1", s.Path, method, ""); r.GetStatusCode() != 404 {
			t.Fatalf("%s after stop: %d", method, r.GetStatusCode())
		}
	}
}

func TestFileModeRejectsOtherViewers(t *testing.T) {
	f := newFileFixture(t, Config{})
	s := f.start("1")
	for _, method := range []string{"GET", "HEAD"} {
		if r := f.call("2", s.Path, method, ""); r.GetStatusCode() != 404 {
			t.Fatalf("other viewer %s: %d", method, r.GetStatusCode())
		}
	}
	if r := f.call("2", "/test/api/media/status?session_id="+s.ID, "GET", ""); r.GetStatusCode() != 404 {
		t.Fatalf("other viewer status: %d", r.GetStatusCode())
	}
	f.call("2", "/test/api/media/stop", "POST", `{"sessionId":"`+s.ID+`"}`)
	if f.released.Load() != 0 {
		t.Fatal("other viewer stopped the session")
	}
	if r := f.call("", "/test/api/media/start", "POST", `{"channelId":"movie-1","mode":"file"}`); r.GetStatusCode() != 401 {
		t.Fatalf("anonymous start: %d", r.GetStatusCode())
	}
}

func TestHeadStaysRejectedForLiveSessionsAndFileOnlyOptsIn(t *testing.T) {
	f := newFileFixture(t, Config{})
	r := f.call("1", "/test/api/media/start", "POST", `{"channelId":"movie-1"}`)
	var live struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
	}
	json.Unmarshal(r.GetBody(), &live)
	if r.GetStatusCode() != 202 || live.Mode != "direct" {
		t.Fatalf("default mode: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if h := f.call("1", live.Path, "HEAD", ""); h.GetStatusCode() != 405 {
		t.Fatalf("live HEAD: %d", h.GetStatusCode())
	}
	if g := f.call("1", live.Path, "GET", ""); g.GetStatusCode() != 200 || g.Headers["X-Silo-Relay-URL"] == "" {
		t.Fatalf("live GET: %d", g.GetStatusCode())
	}
}

func TestFileModeKeepsSessionLimitsAndReleasesRefusedSources(t *testing.T) {
	f := newFileFixture(t, Config{})
	for i := 0; i < 4; i++ {
		f.start("1")
	}
	r := f.call("1", "/test/api/media/start", "POST", `{"channelId":"movie-1","mode":"file"}`)
	if r.GetStatusCode() != 429 {
		t.Fatalf("per-viewer limit: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if f.resolved.Load() != 5 || f.released.Load() != 1 {
		t.Fatalf("resolved %d, released %d: the refused source must be released", f.resolved.Load(), f.released.Load())
	}
}

func TestFileModeRefusesRewindWithoutReservingASource(t *testing.T) {
	f := newFileFixture(t, Config{})
	r := f.call("1", "/test/api/media/start", "POST", `{"channelId":"movie-1","mode":"file","rewind":true}`)
	if r.GetStatusCode() != 400 || f.resolved.Load() != 0 {
		t.Fatalf("rewind with file: %d, resolved %d", r.GetStatusCode(), f.resolved.Load())
	}
}

func TestFileLeaseExpiryReleasesTheSourceOnce(t *testing.T) {
	f := newFileFixture(t, Config{FileLeaseTTL: 300 * time.Millisecond})
	s := f.start("1")
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) && f.released.Load() == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(1200 * time.Millisecond)
	if f.released.Load() != 1 {
		t.Fatalf("release count after expiry: %d", f.released.Load())
	}
	if r := f.call("1", s.Path, "GET", ""); r.GetStatusCode() != 404 {
		t.Fatalf("expired session: %d", r.GetStatusCode())
	}
}

func TestFileSessionsOutliveTheLiveLeaseAndAdminCacheClear(t *testing.T) {
	f := newFileFixture(t, Config{})
	s := f.start("1")
	if r := f.call("1", "/test/api/media/clear", "POST", "", "X-Silo-User-Role", "admin"); r.GetStatusCode() != 200 {
		t.Fatalf("clear: %d", r.GetStatusCode())
	}
	if r := f.call("1", s.Path, "GET", ""); r.GetStatusCode() != 200 || f.released.Load() != 0 {
		t.Fatalf("cache clear ended a file session: %d, released %d", r.GetStatusCode(), f.released.Load())
	}
	// The default lease is minutes, not the live 75 seconds.
	f.c.mu.Lock()
	rec := f.c.records[s.ID]
	ttl := rec.lease()
	f.c.mu.Unlock()
	if ttl != 10*time.Minute {
		t.Fatalf("default file lease %v", ttl)
	}
}

func TestFileModeIsRefusedUnlessThePluginOptsIn(t *testing.T) {
	f := newFileFixture(t, Config{FileAllowed: func(string) bool { return false }})
	if response := f.call("1", "/test/api/media/start", "POST", `{"channelId":"movie-1","mode":"file"}`); response.GetStatusCode() != 409 {
		t.Fatalf("a refused input: %d, want 409", response.GetStatusCode())
	}
	f.c.config.FileAllowed = nil // a plugin written before file mode
	if response := f.call("1", "/test/api/media/start", "POST", `{"channelId":"movie-1","mode":"file"}`); response.GetStatusCode() != 409 {
		t.Fatalf("without opting in: %d, want 409", response.GetStatusCode())
	}
	if f.resolved.Load() != 0 {
		t.Fatal("a refused file start must not resolve or reserve a source")
	}
}

func TestResolveIsToldTheRequestedMode(t *testing.T) {
	f := newFileFixture(t, Config{})
	f.start("1")
	if got, _ := f.mode.Load().(string); got != "file" {
		t.Fatalf("Mode(ctx) = %q, want file", got)
	}
}
