package transcode

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	sharedhttp "github.com/attmonk/silo-plugins/pkg/livemedia/httpclient"
)

// fileSlotWait is how long a request queues for one of the session's upstream
// slots before it is refused. A seeking player abandons its old stream almost
// immediately, so a short wait absorbs that overlap without refusing the seek.
var fileSlotWait = 2 * time.Second

// fileHeaderTimeout bounds the wait for upstream response headers.
const fileHeaderTimeout = 20 * time.Second

// fileIdleTimeout ends one request whose body has made no progress for this long, so a provider
// that stalls after its headers can't hold one of the session's slots indefinitely. A paused
// player that stops reading hits it too; browsers resume with a fresh Range request.
var fileIdleTimeout = 60 * time.Second

var (
	fileRange        = regexp.MustCompile(`^bytes=\d*-\d*$`)
	fileContentRange = regexp.MustCompile(`^bytes (\d+-\d+|\*)/(\d+|\*)$`)
	// Only video container types reach the browser; anything else a provider
	// sends (HTML error pages, tracking types) is replaced.
	fileTypes = map[string]bool{
		"video/mp4": true, "video/webm": true, "video/x-matroska": true, "video/quicktime": true,
		"video/mp2t": true, "video/mpeg": true, "video/x-msvideo": true, "video/ogg": true, "video/x-m4v": true,
	}
)

// allowedFileType returns the lowercase media type without parameters when it
// is on the video allow-list, and "" otherwise.
func allowedFileType(value string) string {
	base, _, _ := strings.Cut(value, ";")
	base = strings.ToLower(strings.TrimSpace(base))
	if fileTypes[base] {
		return base
	}
	return ""
}

// FileContentType maps a container name such as "mp4" or "mkv" to an
// allow-listed video type for FileOptions.ContentType. It returns "" when the
// container is unknown, so the relay falls back to application/octet-stream.
func FileContentType(container string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(container), ".")) {
	case "mp4":
		return "video/mp4"
	case "m4v":
		return "video/x-m4v"
	case "webm":
		return "video/webm"
	case "mkv", "matroska":
		return "video/x-matroska"
	case "mov":
		return "video/quicktime"
	case "ts", "mpegts":
		return "video/mp2t"
	case "avi":
		return "video/x-msvideo"
	}
	return ""
}

func (m *Manager) touch(s *session) {
	m.mu.Lock()
	if m.sessions[s.id] == s {
		s.lastSeen = time.Now()
	}
	m.mu.Unlock()
}

// serveFile answers one GET or HEAD for a file session. Every request is
// independent: it forwards Range upstream, passes a fixed set of safe response
// headers, and never ends the session, whatever happens to its body.
func (m *Manager) serveFile(w http.ResponseWriter, r *http.Request, s *session, resource string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m.mu.Lock()
	raw, client := s.resources[resource], s.client
	live := m.sessions[s.id] == s && !m.expiredLocked(s)
	m.mu.Unlock()
	if !live || resource != "input" || raw == "" {
		http.NotFound(w, r)
		return
	}
	defer m.touch(s)

	wait := time.NewTimer(fileSlotWait)
	defer wait.Stop()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-wait.C:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests for this file", http.StatusTooManyRequests)
		return
	case <-r.Context().Done():
		return
	case <-s.ctx.Done():
		http.NotFound(w, r)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	headerDeadline := time.AfterFunc(fileHeaderTimeout, cancel)
	defer headerDeadline.Stop()

	byteRange := r.Header.Get("Range")
	if len(byteRange) > 64 || !fileRange.MatchString(byteRange) {
		byteRange = "" // a multi-range or malformed value is answered with the whole file
	}
	fetch := func(method string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, raw, nil)
		if err != nil {
			return nil, err
		}
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		// Identity keeps Content-Length and Content-Range truthful for the bytes
		// we pass on; the transport would otherwise decompress and drop them.
		req.Header.Set("Accept-Encoding", "identity")
		return client.Do(req)
	}
	response, err := fetch(r.Method)
	if r.Method == http.MethodHead && err == nil && (response.StatusCode == http.StatusMethodNotAllowed || response.StatusCode == http.StatusNotImplemented) {
		// Some providers refuse HEAD. Ask for the headers with GET and drop the body.
		response.Body.Close()
		response, err = fetch(http.MethodGet)
	}
	if err != nil || response == nil {
		// err can carry the provider URL; neither it nor the URL leaves this function.
		http.Error(w, "source unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	headerDeadline.Stop()
	if status, headers := sharedhttp.MediaFailure(response); status != 0 {
		for name, values := range headers {
			w.Header()[name] = values
		}
		http.Error(w, "source unavailable", status)
		return
	}
	if encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding"))); encoding != "" && encoding != "identity" {
		http.Error(w, "source unavailable", http.StatusBadGateway)
		return
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		http.Error(w, "source unavailable", http.StatusBadGateway)
		return
	}

	header := w.Header()
	kind := allowedFileType(response.Header.Get("Content-Type"))
	if kind == "" {
		kind = s.contentType
	}
	if kind == "" {
		kind = "application/octet-stream"
	}
	header.Set("Content-Type", kind)
	if response.ContentLength >= 0 {
		header.Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	}
	if value := response.Header.Get("Content-Range"); fileContentRange.MatchString(value) {
		header.Set("Content-Range", value)
	}
	if value := strings.ToLower(strings.TrimSpace(response.Header.Get("Accept-Ranges"))); value == "bytes" || value == "none" {
		header.Set("Accept-Ranges", value)
	}
	w.WriteHeader(response.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	// Send the headers now: a slow first byte must not look like a missing response.
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	idle := time.AfterFunc(fileIdleTimeout, cancel)
	defer idle.Stop()
	io.CopyBuffer(&leaseWriter{flushWriter: flushWriter{w}, renew: func() { m.touch(s) }, progress: func() { idle.Reset(fileIdleTimeout) }, last: time.Now()}, response.Body, make([]byte, 32<<10))
}

// leaseRenewEvery is how often bytes flowing through a request renew the session's lease.
var leaseRenewEvery = 5 * time.Second

// leaseWriter renews the session's lease while bytes are flowing, so one long
// stream keeps a movie alive even if a throttled background tab misses a heartbeat.
type leaseWriter struct {
	flushWriter
	renew    func()
	progress func()
	last     time.Time
}

func (w *leaseWriter) Write(b []byte) (int, error) {
	if w.progress != nil {
		w.progress()
	}
	if time.Since(w.last) > leaseRenewEvery {
		w.last = time.Now()
		w.renew()
	}
	return w.flushWriter.Write(b)
}
