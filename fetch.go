package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

// Wizards can answer 503 with a Retry-After of an hour, which the default
// backoff waits out in full before every retry; never wait past RetryWaitMax
func cappedBackoff(minWait, maxWait time.Duration, attempt int, resp *http.Response) time.Duration {
	return min(retryablehttp.DefaultBackoff(minWait, maxWait, attempt, resp), maxWait)
}

// Use one browser User-Agent for every httpGet request, avoiding host-specific
// overrides. Scalefast requires it; the Scryfall API identifies the app separately.
const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// The longest any single attempt waits for its response; retries follow
const requestTimeout = 60 * time.Second

func newRetryClient() *retryablehttp.Client {
	client := retryablehttp.NewClient()
	client.Backoff = cappedBackoff
	client.HTTPClient.Timeout = requestTimeout
	return client
}

// One client for every page, image and catalog fetch, so connections are
// reused across a run; it logs each request and retry to stderr
var httpClient = newRetryClient()

// GET link, failing on any status outside 2xx so that an error page is never
// parsed as content; the caller closes the body
func httpGet(ctx context.Context, link string) (*http.Response, error) {
	req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", link, resp.Status)
	}
	return resp, nil
}
