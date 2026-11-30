package transcode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sharedhttp "github.com/attmonk/silo-plugins/pkg/livemedia/httpclient"
)

func fileManager(t *testing.T, config Config) *Manager {
	t.Helper()
	if config.Root == "" {
		config.Root = t.TempDir()
	}
	if config.MaxSessions == 0 {
		config.MaxSessions = 8
	}
	m := New(config)
	t.Cleanup(m.Close)
	return m
}

func startFile(t *testing.T, m *Manager, owner, source string, options FileOptions) (Status, string) {
	t.Helper()
	s, err := m.StartFile(owner, "movie", source, http.DefaultClient, options)
	if err != nil {
		t.Fatal(err)
	}
	target, err := m.RelayURL(s.ID, owner, "input")
	if err != nil {
		t.Fatal(err)
	}
	return s, target
}

func do(t *testing.T, method, target, byteRange string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if byteRange != "" {
		request.Header.Set("Range", byteRange)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, body
}

func TestFileRelayPassesRangeAndOnlySafeHeaders(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=4-8" {
			t.Errorf("range was not forwarded: %q", r.Header.Get("Range"))
		}
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("upstream may compress a ranged body: %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 4-8/20")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Set-Cookie", "account=private")
		w.Header().Set("X-Provider-Token", "private")
		w.Header().Set("Content-Disposition", "attachment; filename=private.mp4")
		w.WriteHeader(206)
		io.WriteString(w, "video")
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL+"/get?password=private", FileOptions{})
	response, body := do(t, "GET", target, "bytes=4-8")
	if response.StatusCode != 206 || string(body) != "video" {
		t.Fatalf("range response: %d %q", response.StatusCode, body)
	}
	want := map[string]string{"Content-Range": "bytes 4-8/20", "Accept-Ranges": "bytes", "Content-Type": "video/mp4", "Content-Length": "5"}
	for name, value := range want {
		if response.Header.Get(name) != value {
			t.Fatalf("%s = %q, want %q", name, response.Header.Get(name), value)
		}
	}
	for _, name := range []string{"Set-Cookie", "X-Provider-Token", "Content-Disposition"} {
		if response.Header.Get(name) != "" {
			t.Fatalf("upstream header %s leaked", name)
		}
	}
}

func TestFileRelayServesOverlappingRangesOnOneSession(t *testing.T) {
	var arrived atomic.Int32
	both := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both: // neither answers until both are in flight at once
		case <-time.After(3 * time.Second):
			http.Error(w, "not overlapping", 500)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-3/8")
		w.WriteHeader(206)
		io.WriteString(w, "data")
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{})
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, byteRange := range []string{"bytes=0-3", "bytes=4-7"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, _ := do(t, "GET", target, byteRange)
			codes[i] = response.StatusCode
		}()
	}
	wg.Wait()
	if codes[0] != 206 || codes[1] != 206 {
		t.Fatalf("overlapping requests: %v", codes)
	}
}

func TestFileSessionSurvivesFinishedAndAbortedRequests(t *testing.T) {
	var released atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		if r.Header.Get("Range") == "bytes=0-" {
			w.WriteHeader(206)
			w.Write([]byte("start"))
			w.(http.Flusher).Flush()
			<-r.Context().Done() // a seek abandons this stream
			return
		}
		io.WriteString(w, "complete")
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	session, target := startFile(t, m, "viewer", source.URL, FileOptions{OnStop: func() { released.Add(1) }})
	if _, body := do(t, "GET", target, ""); string(body) != "complete" {
		t.Fatalf("first body: %q", body)
	}
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
	request.Header.Set("Range", "bytes=0-")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 5)
	if _, err = io.ReadFull(response.Body, buffer); err != nil {
		t.Fatal(err)
	}
	cancel()
	response.Body.Close()
	time.Sleep(100 * time.Millisecond)
	if _, err = m.Status(session.ID, "viewer"); err != nil {
		t.Fatal("session ended with a request:", err)
	}
	next, err := m.RelayURL(session.ID, "viewer", "input")
	if err != nil {
		t.Fatal("relay URL unavailable after an aborted request:", err)
	}
	if _, body := do(t, "GET", next, ""); string(body) != "complete" {
		t.Fatalf("request after abort: %q", body)
	}
	if released.Load() != 0 {
		t.Fatal("source released while the viewer was still watching")
	}
}

func TestFileRelaySupportsHeadAndFallsBackWhenUpstreamRefusesIt(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		var methods []string
		var mu sync.Mutex
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			methods = append(methods, r.Method)
			mu.Unlock()
			if r.Method == "HEAD" && refuse {
				http.Error(w, "no head", 405)
				return
			}
			w.Header().Set("Content-Type", "video/webm")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "11")
			if r.Method == "HEAD" {
				return
			}
			io.WriteString(w, "movie-bytes")
		}))
		m := fileManager(t, Config{})
		_, target := startFile(t, m, "viewer", source.URL, FileOptions{})
		response, body := do(t, "HEAD", target, "")
		if response.StatusCode != 200 || len(body) != 0 || response.Header.Get("Content-Length") != "11" || response.Header.Get("Accept-Ranges") != "bytes" || response.Header.Get("Content-Type") != "video/webm" {
			t.Fatalf("refuse=%v HEAD: %d %q %v", refuse, response.StatusCode, body, response.Header)
		}
		mu.Lock()
		if methods[0] != "HEAD" {
			t.Fatalf("refuse=%v upstream saw %v first", refuse, methods)
		}
		mu.Unlock()
		source.Close()
	}
}

func TestFileLeaseExpiryEndsSessionAndReleasesOnce(t *testing.T) {
	var released atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer source.Close()
	m := fileManager(t, Config{})
	session, target := startFile(t, m, "viewer", source.URL, FileOptions{LeaseTTL: 300 * time.Millisecond, OnStop: func() { released.Add(1) }})
	// Requests and status calls keep a quiet session alive well past one TTL.
	for i := 0; i < 4; i++ {
		time.Sleep(150 * time.Millisecond)
		if i%2 == 0 {
			do(t, "GET", target, "")
		} else if _, err := m.Status(session.ID, "viewer"); err != nil {
			t.Fatal("renewed session expired:", err)
		}
	}
	if released.Load() != 0 {
		t.Fatal("renewed session was released")
	}
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) && released.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if released.Load() != 1 {
		t.Fatalf("release count after expiry: %d", released.Load())
	}
	if _, err := m.RelayURL(session.ID, "viewer", "input"); err != ErrSession {
		t.Fatal("expired session still served", err)
	}
	m.Stop(session.ID, "viewer")
	time.Sleep(1200 * time.Millisecond)
	if released.Load() != 1 {
		t.Fatalf("release ran %d times", released.Load())
	}
}

func TestFileSessionRejectsOtherOwners(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer source.Close()
	var released atomic.Int32
	m := fileManager(t, Config{})
	session, _ := startFile(t, m, "viewer", source.URL, FileOptions{OnStop: func() { released.Add(1) }})
	if _, err := m.RelayURL(session.ID, "other", "input"); err != ErrSession {
		t.Fatal("other viewer adopted the file session", err)
	}
	if _, err := m.Status(session.ID, "other"); err != ErrSession {
		t.Fatal("other viewer read status", err)
	}
	if err := m.Stop(session.ID, "other"); err != ErrSession || released.Load() != 0 {
		t.Fatal("other viewer stopped the session", err)
	}
	if _, err := m.RelayURL(session.ID, "viewer", "unlisted"); err != ErrSession {
		t.Fatal("unknown resource accepted", err)
	}
}

func TestFileRelayReplacesDisallowedContentTypes(t *testing.T) {
	cases := []struct{ upstream, hint, want string }{
		{"text/html; charset=utf-8", "", "application/octet-stream"},
		{"", "", "application/octet-stream"},
		{"application/x-provider-secret", "video/mp4", "video/mp4"},
		{"text/html", "text/html", "application/octet-stream"}, // a hint is allow-listed too
		{"VIDEO/MP4; codecs=avc1", "", "video/mp4"},
		{"video/x-matroska", "", "video/x-matroska"},
	}
	for _, tc := range cases {
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.upstream != "" {
				w.Header().Set("Content-Type", tc.upstream)
			} else {
				w.Header()["Content-Type"] = nil
			}
			io.WriteString(w, "x")
		}))
		m := fileManager(t, Config{})
		_, target := startFile(t, m, "viewer", source.URL, FileOptions{ContentType: tc.hint})
		response, _ := do(t, "GET", target, "")
		if got := response.Header.Get("Content-Type"); got != tc.want {
			t.Fatalf("upstream %q hint %q: Content-Type %q, want %q", tc.upstream, tc.hint, got, tc.want)
		}
		source.Close()
	}
}

func TestFileRelayCapsConcurrentUpstreamRequests(t *testing.T) {
	previous := fileSlotWait
	fileSlotWait = 100 * time.Millisecond
	defer func() { fileSlotWait = previous }()
	hold := make(chan struct{})
	var inFlight atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inFlight.Add(1)
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-hold
	}))
	defer source.Close()
	defer close(hold)
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{MaxConcurrent: 2})
	for i := 0; i < 2; i++ {
		response, err := http.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
	}
	response, _ := do(t, "GET", target, "")
	if response.StatusCode != 429 || response.Header.Get("Retry-After") == "" || inFlight.Load() != 2 {
		t.Fatalf("third request: %d, %d upstream requests", response.StatusCode, inFlight.Load())
	}
}

func TestFileRelayUsesTheRestrictedClientAndNeverReportsSourceDetails(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("restricted client reached a private address")
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	secret := "?password=private-credential"
	session, err := m.StartFile("viewer", "movie", source.URL+"/movie.mp4"+secret, sharedhttp.NewRestricted(), FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	target, _ := m.RelayURL(session.ID, "viewer", "input")
	response, body := do(t, "GET", target, "")
	if response.StatusCode != 502 {
		t.Fatalf("guarded fetch returned %d", response.StatusCode)
	}
	for _, leak := range []string{"private-credential", source.URL, "127.0.0.1"} {
		if strings.Contains(string(body), leak) {
			t.Fatalf("error body leaked %q: %s", leak, body)
		}
	}
	// The same session still works with an allowed host: it was not killed by the failure.
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer allowed.Close()
	host := strings.TrimPrefix(allowed.URL, "http://")
	session2, err := m.StartFile("viewer", "movie", allowed.URL, sharedhttp.NewRestricted(strings.Split(host, ":")[0]), FileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	target2, _ := m.RelayURL(session2.ID, "viewer", "input")
	if _, body := do(t, "GET", target2, ""); string(body) != "ok" {
		t.Fatalf("allowed host: %q", body)
	}
}

func TestFileRelayRejectsEncodedAndFailingUpstreams(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "token=private")
		w.Header().Set("Location", "https://private.invalid/")
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			io.WriteString(w, "x")
		case "/missing":
			http.Error(w, "missing", 404)
		case "/range", "/bad-range":
			value := "bytes */20"
			if r.URL.Path == "/bad-range" {
				value = "bytes */18446744073709551616"
			}
			w.Header().Set("Content-Range", value)
			http.Error(w, "private range details", 416)
		case "/busy", "/date-busy", "/bad-retry":
			value := "4"
			if r.URL.Path == "/date-busy" {
				value = "Wed, 21 Oct 2037 07:28:00 GMT"
			} else if r.URL.Path == "/bad-retry" {
				value = "private"
			}
			w.Header().Set("Retry-After", value)
			http.Error(w, "private retry details", 429)
		case "/unavailable":
			w.Header().Set("Retry-After", "5")
			http.Error(w, "private outage details", 503)
		default:
			http.Error(w, "boom "+r.URL.RawQuery, 500)
		}
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	for _, tc := range []struct {
		path, contentRange, retry string
		status                    int
	}{
		{path: "/gzip", status: 502}, {path: "/missing", status: 404}, {path: "/error?token=private", status: 502},
		{path: "/range", status: 416, contentRange: "bytes */20"}, {path: "/bad-range", status: 416},
		{path: "/busy", status: 429, retry: "4"}, {path: "/date-busy", status: 429, retry: "Wed, 21 Oct 2037 07:28:00 GMT"},
		{path: "/bad-retry", status: 429}, {path: "/unavailable", status: 503, retry: "5"},
	} {
		session, target := startFile(t, m, "viewer", source.URL+tc.path, FileOptions{})
		response, body := do(t, "GET", target, "")
		if response.StatusCode != tc.status || strings.Contains(string(body), "private") {
			t.Errorf("%s: %d %q", tc.path, response.StatusCode, body)
		}
		if response.Header.Get("Content-Range") != tc.contentRange || response.Header.Get("Retry-After") != tc.retry || response.Header.Get("Set-Cookie") != "" || response.Header.Get("Location") != "" {
			t.Errorf("%s: unsafe or missing headers: %v", tc.path, response.Header)
		}
		m.Stop(session.ID, "viewer")
	}
}

func TestFileRelayRejectsMutatingMethods(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("upstream reached") }))
	defer source.Close()
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{})
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		if response, _ := do(t, method, target, ""); response.StatusCode != 405 {
			t.Fatalf("%s returned %d", method, response.StatusCode)
		}
	}
}

func TestFileSessionsShareViewerAndGlobalCapacity(t *testing.T) {
	m := fileManager(t, Config{MaxSessions: 3, MaxPerViewer: 2})
	start := func(owner string) error {
		_, err := m.StartFile(owner, "movie", "http://example.invalid/movie.mp4", http.DefaultClient, FileOptions{})
		return err
	}
	if start("a") != nil || start("a") != nil {
		t.Fatal("sessions within the limit were refused")
	}
	if err := start("a"); err != ErrCapacity {
		t.Fatalf("per-viewer limit: %v", err)
	}
	if _, err := m.StartRelay("a", "live", "http://example.invalid/live.ts", http.DefaultClient); err != ErrCapacity {
		t.Fatalf("live relay ignored file sessions: %v", err)
	}
	if start("b") != nil {
		t.Fatal("second viewer refused below the global limit")
	}
	if err := start("c"); err != ErrCapacity {
		t.Fatalf("global limit: %v", err)
	}
}

func TestLiveRelayStillEndsWhenItsBodyEndsAndRejectsOverlap(t *testing.T) {
	var released atomic.Int32
	hold := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			io.WriteString(w, "live-bytes") // the relay sniffs the first seven bytes
			w.(http.Flusher).Flush()
			<-hold
			return
		}
		io.WriteString(w, "live-bytes")
	}))
	defer source.Close()
	defer close(hold)
	m := fileManager(t, Config{})
	held, err := m.StartRelay("viewer", "live", source.URL+"/hold", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	heldTarget, _ := m.RelayURL(held.ID, "viewer", "input")
	first, err := http.Get(heldTarget)
	if err != nil {
		t.Fatal(err)
	}
	if response, _ := do(t, "GET", heldTarget, ""); response.StatusCode != 409 {
		t.Fatalf("overlapping live request returned %d", response.StatusCode)
	}
	defer first.Body.Close()
	ended, err := m.StartRelay("viewer", "live", source.URL+"/end", http.DefaultClient, RelayOptions{OnStop: func() { released.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	target, _ := m.RelayURL(ended.ID, "viewer", "input")
	do(t, "GET", target, "")
	if released.Load() != 1 {
		t.Fatalf("live relay release count %d", released.Load())
	}
	if _, err := m.RelayURL(ended.ID, "viewer", "input"); err != ErrSession {
		t.Fatal("live relay survived its body")
	}
}

func TestFileRelayFreesASlotWhenAClientDisconnects(t *testing.T) {
	previous := fileSlotWait
	fileSlotWait = 100 * time.Millisecond
	defer func() { fileSlotWait = previous }()
	hold := make(chan struct{})
	defer close(hold)
	var calls atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-hold:
			case <-r.Context().Done():
			}
			return
		}
		io.WriteString(w, "ok")
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{MaxConcurrent: 2})
	var held []*http.Response
	for i := 0; i < 2; i++ {
		response, err := http.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, response)
	}
	defer held[1].Body.Close()
	if response, _ := do(t, "GET", target, ""); response.StatusCode != 429 {
		t.Fatalf("with both slots held: %d, want 429", response.StatusCode)
	}
	held[0].Body.Close() // the player abandons a stream when it seeks
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if response, body := do(t, "GET", target, ""); response.StatusCode == 200 && string(body) == "ok" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("a disconnected client's slot was never freed")
}

func TestFlowingBytesKeepAFileSessionAlivePastItsLease(t *testing.T) {
	previous := leaseRenewEvery
	leaseRenewEvery = 50 * time.Millisecond
	defer func() { leaseRenewEvery = previous }()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		for i := 0; i < 50; i++ { // 2.5s of trickle, well past the 400ms lease and two reaper ticks
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer source.Close()
	var released atomic.Int32
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{LeaseTTL: 400 * time.Millisecond, OnStop: func() { released.Add(1) }})
	_, body := do(t, "GET", target, "") // no status polls while it plays
	if len(body) != 50 || released.Load() != 0 {
		t.Fatalf("got %d bytes, released %d times: a flowing stream must renew its lease", len(body), released.Load())
	}
}

func TestFileRelayDropsMultiAndOversizedRanges(t *testing.T) {
	var seen atomic.Value
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Range"))
		io.WriteString(w, "whole")
	}))
	defer source.Close()
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{})
	for _, value := range []string{"bytes=0-1,5-6", "bytes=" + strings.Repeat("1", 70) + "-", "items=0-5"} {
		seen.Store("unset")
		do(t, "GET", target, value)
		if got := seen.Load(); got != "" {
			t.Fatalf("Range %q reached the provider as %q, want none", value, got)
		}
	}
}

func TestAStalledUpstreamFreesItsSlot(t *testing.T) {
	previous := fileIdleTimeout
	fileIdleTimeout = 150 * time.Millisecond
	defer func() { fileIdleTimeout = previous }()
	release := make(chan struct{})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, "x")
		w.(http.Flusher).Flush()
		select { // the provider stalls after its first byte
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// Deferred calls run last-first: unblock the handler before closing the server.
	defer source.Close()
	defer close(release)
	m := fileManager(t, Config{})
	_, target := startFile(t, m, "viewer", source.URL, FileOptions{})
	done := make(chan struct{})
	go func() {
		do(t, "GET", target, "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a stalled upstream kept the request open past the idle timeout")
	}
}
