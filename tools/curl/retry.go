package curl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func retryableStatus(status int) bool {
	switch status {
	case 408, 429, 500, 502, 503, 504, 522, 524:
		return true
	default:
		return false
	}
}

func (r *Request) retryDelay(resp *http.Response, attempt int, now time.Time) time.Duration {
	delay := r.RetryDelay
	if delay == 0 {
		// Saturate before shifting, including for arbitrarily large --retry.
		delay = 600 * time.Second
		if attempt < 10 {
			delay = min(time.Second<<attempt, delay)
		}
	}
	if resp == nil {
		return delay
	}
	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return time.Duration(math.MaxInt64)
		}
		return max(delay, time.Duration(seconds)*time.Second)
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(delay, date.Sub(now))
	}
	return delay
}

// waitForRetry gates the next attempt, not the duration of an attempt already
// running. The invocation context remains the hard limit across all attempts.
func (r *Request) waitForRetry(ctx context.Context, started time.Time, attempt int, resp *http.Response, stderr io.Writer) (bool, error) {
	delay := r.retryDelay(resp, attempt, time.Now())
	if r.RetryMaxTime > 0 && delay >= r.RetryMaxTime-time.Since(started) {
		return false, nil
	}
	if !r.Silent {
		fmt.Fprintf(stderr, "Warning: Transient problem. Will retry in %g seconds. %d retries left.\n", delay.Seconds(), r.Retry-attempt)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return r.RetryMaxTime == 0 || time.Since(started) < r.RetryMaxTime, nil
}
