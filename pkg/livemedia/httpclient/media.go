package httpclient

import (
	"net/http"
	"strconv"
	"strings"
)

// MediaFailure preserves useful error statuses without forwarding provider
// bodies or arbitrary headers. A zero status means the response succeeded.
func MediaFailure(response *http.Response) (int, http.Header) {
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return 0, nil
	}
	header := make(http.Header)
	status := response.StatusCode
	switch status {
	case http.StatusNotFound, http.StatusGone:
		status = http.StatusNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		value := strings.TrimSpace(response.Header.Get("Retry-After"))
		if _, err := strconv.ParseUint(value, 10, 32); err == nil {
			header.Set("Retry-After", value)
		} else if _, err := http.ParseTime(value); err == nil {
			header.Set("Retry-After", value)
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if value, ok := strings.CutPrefix(strings.TrimSpace(response.Header.Get("Content-Range")), "bytes */"); ok {
			if size, err := strconv.ParseUint(value, 10, 64); err == nil {
				header.Set("Content-Range", "bytes */"+strconv.FormatUint(size, 10))
			}
		}
	default:
		status = http.StatusBadGateway
	}
	header.Set("Cache-Control", "no-store")
	return status, header
}
