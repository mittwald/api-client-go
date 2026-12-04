package httpclient

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/mittwald/api-client-go/pkg/util/httputil"
)

type eventualConsistencyClient struct {
	inner RequestRunner

	mu          sync.Mutex
	lastEventId string
}

// NewEventualConsistentClient adds support for the eventual consistency behaviour
// as documented in [1] to a client.
//
// The returned client is safe for concurrent use. It remembers the newest event
// ID it has seen in a response to a mutating request, and uses that ID for all
// subsequent requests.
//
// [1]: https://developer.mittwald.de/docs/v2/api/intro/#eventual-consistency
func NewEventualConsistentClient(inner RequestRunner) RequestRunner {
	return &eventualConsistencyClient{inner: inner}
}

func (e *eventualConsistencyClient) currentEventId() string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.lastEventId
}

// observeEventId records an event ID from a response. Since responses to
// concurrent requests may arrive in any order, the stored ID is only replaced
// by a newer one; it never moves backwards.
func (e *eventualConsistencyClient) observeEventId(eventId string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if isNewerEventId(eventId, e.lastEventId) {
		e.lastEventId = eventId
	}
}

// isNewerEventId reports whether candidate refers to a later event than current.
// Event IDs are ordered numerically. If either ID cannot be parsed as a number,
// the candidate wins, so that unexpected ID formats do not get the client stuck
// on a stale ID.
func isNewerEventId(candidate, current string) bool {
	if current == "" {
		return true
	}

	candidateNum, candidateErr := parseEventId(candidate)
	currentNum, currentErr := parseEventId(current)
	if candidateErr != nil || currentErr != nil {
		return true
	}

	return candidateNum > currentNum
}

func parseEventId(eventId string) (uint64, error) {
	eventId = strings.TrimPrefix(eventId, "W/")
	eventId = strings.Trim(eventId, `"`)

	return strconv.ParseUint(eventId, 10, 64)
}

func (e *eventualConsistencyClient) Do(request *http.Request) (*http.Response, error) {
	// Read the event ID once, and use the same value for the initial request
	// and a possible retry, regardless of what concurrent requests observe in
	// the meantime.
	eventId := e.currentEventId()

	if eventId != "" && !httputil.CanRetry(request) {
		request.Header.Set("If-Event-Reached", eventId)
	}

	response, err := e.inner.Do(request)
	if err != nil {
		return response, err
	}

	if eventId != "" && (response.StatusCode == 403 || response.StatusCode == 404) && httputil.CanRetry(request) {
		retryRequest, ok := cloneRequestForRetry(request)
		if !ok {
			return response, nil
		}

		retryRequest.Header.Set("If-Event-Reached", eventId)

		// The first response is discarded; drain and close its body, so the
		// underlying connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrainBytes))
		_ = response.Body.Close()

		response, err = e.inner.Do(retryRequest)
		if err != nil {
			return response, err
		}
	}

	// The API only returns event IDs for mutating requests. Ignore ETags on
	// other responses, since those may be regular HTTP cache validators.
	if isMutating(request) {
		if etag := response.Header.Get("ETag"); etag != "" {
			e.observeEventId(etag)
		}
	}

	return response, nil
}

// maxDrainBytes limits how much of a discarded response body is read before
// closing it. Larger bodies are not worth reading just to reuse the connection.
const maxDrainBytes = 64 << 10

// cloneRequestForRetry creates a copy of request that can be sent again. The
// original request's body has already been consumed by the first attempt, so
// the copy gets a fresh body from request.GetBody. If the request has a body
// that cannot be recreated, the request cannot be retried.
func cloneRequestForRetry(request *http.Request) (*http.Request, bool) {
	retryRequest := request.Clone(request.Context())

	if request.Body == nil || request.Body == http.NoBody {
		return retryRequest, true
	}

	if request.GetBody == nil {
		return nil, false
	}

	body, err := request.GetBody()
	if err != nil {
		return nil, false
	}

	retryRequest.Body = body
	return retryRequest, true
}

func isMutating(request *http.Request) bool {
	switch request.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}
