package tekton

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client behavior constants: one page of list results, how many pages a
// listing may follow, how many times a failed read is retried, the backoff
// base between retries and the per-request timeout.
const (
	listPageSize   = 500
	maxAttempts    = 3
	baseBackoff    = 500 * time.Millisecond
	requestTimeout = 60 * time.Second
)

// The Tekton API: PipelineRun and TaskRun live in the v1 API group. The
// resources a listing asks for.
const (
	apiRoot              = "/apis/tekton.dev/v1"
	resourcePipelineRuns = "pipelineruns"
	resourceTaskRuns     = "taskruns"
)

// client is a read-only Kubernetes API client: bearer token auth, JSON
// decoding, and retries on transport errors and 5xx responses.
type client struct {
	server string
	token  string
	http   *http.Client
}

// get fetches path (already carrying its query) and decodes JSON into out.
func (c *client) get(ctx context.Context, path string, out any) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.server+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
		} else {
			body, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case rerr != nil:
				lastErr = rerr
			case resp.StatusCode == http.StatusOK:
				return json.Unmarshal(body, out)
			case resp.StatusCode >= 500:
				lastErr = fmt.Errorf("kubernetes %s: %d", path, resp.StatusCode)
			default:
				return fmt.Errorf("kubernetes %s: %d: %s", path, resp.StatusCode, brief(body))
			}
		}
		if attempt == maxAttempts-1 {
			break
		}
		// Wait out the backoff, still honouring cancellation.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(baseBackoff << attempt):
		}
	}
	return fmt.Errorf("kubernetes %s: giving up after %d attempts: %w", path, maxAttempts, lastErr)
}

// brief renders a short prefix of an API error body, so an error message
// still names the server's reason without quoting a whole page.
func brief(b []byte) string {
	const maxBody = 200
	if len(b) > maxBody {
		b = b[:maxBody]
	}
	return strings.TrimSpace(string(b))
}

// list pages one namespaced Tekton resource with continue tokens: each
// response carries the token of the next page, and an empty token ends the
// listing. maxPages caps the pages followed; a listing stopped there is
// silently truncated, like the GitHub run list at its page ceiling. extra,
// when set, adds query parameters (labelSelector) to every request.
func list[T any](ctx context.Context, c *client, namespace, resource string, maxPages int, extra url.Values) ([]T, error) {
	q := url.Values{"limit": {strconv.Itoa(listPageSize)}}
	for k, vs := range extra {
		q[k] = vs
	}
	var out []T
	for page := 0; page < maxPages; page++ {
		var d struct {
			Items    []T `json:"items"`
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
		}
		path := apiRoot + "/namespaces/" + namespace + "/" + resource + "?" + q.Encode()
		if err := c.get(ctx, path, &d); err != nil {
			return nil, err
		}
		out = append(out, d.Items...)
		if d.Metadata.Continue == "" {
			return out, nil
		}
		q.Set("continue", d.Metadata.Continue)
	}
	return out, nil
}
