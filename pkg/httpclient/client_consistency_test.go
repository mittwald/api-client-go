package httpclient_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mittwald/api-client-go/pkg/httpclient"
)

type runnerFunc func(*http.Request) (*http.Response, error)

func (f runnerFunc) Do(r *http.Request) (*http.Response, error) {
	return f(r)
}

func responseWithETag(status int, etag string) *http.Response {
	res := &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
	}
	if etag != "" {
		res.Header.Set("ETag", etag)
	}
	return res
}

func mustRequest(t *testing.T, method, url string) *http.Request {
	t.Helper()

	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// Run with -race to detect unsynchronized access to the stored event ID.
func TestEventualConsistencyClientConcurrentRequests(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, n.Add(1)))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := httpclient.NewEventualConsistentClient(srv.Client())

	var wg sync.WaitGroup
	for i := range 8 {
		method := http.MethodGet
		if i%2 == 0 {
			method = http.MethodPost
		}

		wg.Go(func() {
			for range 20 {
				res, err := client.Do(mustRequest(t, method, srv.URL))
				if err != nil {
					t.Error(err)
					return
				}
				_ = res.Body.Close()
			}
		})
	}
	wg.Wait()
}

func TestEventualConsistencyClientKeepsNewestEventId(t *testing.T) {
	etags := []string{"101", "100"}
	var seen []string

	client := httpclient.NewEventualConsistentClient(runnerFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get("If-Event-Reached"))

		etag := ""
		if len(etags) > 0 {
			etag, etags = etags[0], etags[1:]
		}
		return responseWithETag(http.StatusOK, etag), nil
	}))

	for range 3 {
		if _, err := client.Do(mustRequest(t, http.MethodPost, "http://api.test/v2/foo")); err != nil {
			t.Fatal(err)
		}
	}

	// The second response carries an older event ID (100) than the first one
	// (101), e.g. because it belongs to a slower concurrent request. The client
	// must keep waiting for the newer event.
	expected := []string{"", "101", "101"}
	for i := range expected {
		if seen[i] != expected[i] {
			t.Errorf("request %d: expected If-Event-Reached %q, got %q", i, expected[i], seen[i])
		}
	}
}

func TestEventualConsistencyClientComparesEventIdsNumerically(t *testing.T) {
	// 99, 100, 98 is chosen so that a lexicographic comparison ("99" > "100")
	// would give a different result than a numeric one.
	tests := []struct {
		name     string
		etags    []string
		expected []string
	}{
		{
			name:     "plain",
			etags:    []string{`99`, `100`, `98`},
			expected: []string{``, `99`, `100`, `100`},
		},
		{
			name:     "quoted",
			etags:    []string{`"99"`, `"100"`, `"98"`},
			expected: []string{``, `"99"`, `"100"`, `"100"`},
		},
		{
			name:     "weak prefix, plain",
			etags:    []string{`W/99`, `W/100`, `W/98`},
			expected: []string{``, `W/99`, `W/100`, `W/100`},
		},
		{
			name:     "weak prefix, quoted",
			etags:    []string{`W/"99"`, `W/"100"`, `W/"98"`},
			expected: []string{``, `W/"99"`, `W/"100"`, `W/"100"`},
		},
		{
			name:     "mixed formats, newer ID replaces older one",
			etags:    []string{`99`, `"100"`, `W/101`, `W/"102"`},
			expected: []string{``, `99`, `"100"`, `W/101`, `W/"102"`},
		},
		{
			name:     "mixed formats, older ID is ignored",
			etags:    []string{`W/"100"`, `W/99`, `"98"`, `97`},
			expected: []string{``, `W/"100"`, `W/"100"`, `W/"100"`, `W/"100"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			etags := tt.etags
			var seen []string

			client := httpclient.NewEventualConsistentClient(runnerFunc(func(r *http.Request) (*http.Response, error) {
				seen = append(seen, r.Header.Get("If-Event-Reached"))

				etag := ""
				if len(etags) > 0 {
					etag, etags = etags[0], etags[1:]
				}
				return responseWithETag(http.StatusOK, etag), nil
			}))

			for range tt.expected {
				if _, err := client.Do(mustRequest(t, http.MethodPost, "http://api.test/v2/foo")); err != nil {
					t.Fatal(err)
				}
			}

			for i := range tt.expected {
				if seen[i] != tt.expected[i] {
					t.Errorf("request %d: expected If-Event-Reached %q, got %q", i, tt.expected[i], seen[i])
				}
			}
		})
	}
}

func TestEventualConsistencyClientRetriesReadWithEventId(t *testing.T) {
	var seen []string

	client := httpclient.NewEventualConsistentClient(runnerFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Method+" "+r.Header.Get("If-Event-Reached"))

		switch {
		case r.Method == http.MethodPost:
			return responseWithETag(http.StatusCreated, "42"), nil
		case r.Header.Get("If-Event-Reached") == "":
			return responseWithETag(http.StatusNotFound, ""), nil
		default:
			return responseWithETag(http.StatusOK, ""), nil
		}
	}))

	if _, err := client.Do(mustRequest(t, http.MethodPost, "http://api.test/v2/foo")); err != nil {
		t.Fatal(err)
	}

	res, err := client.Do(mustRequest(t, http.MethodGet, "http://api.test/v2/foo/1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Errorf("expected status 200 after retry, got %d", res.StatusCode)
	}

	expected := []string{"POST ", "GET ", "GET 42"}
	if len(seen) != len(expected) {
		t.Fatalf("expected requests %q, got %q", expected, seen)
	}
	for i := range expected {
		if seen[i] != expected[i] {
			t.Errorf("request %d: expected %q, got %q", i, expected[i], seen[i])
		}
	}
}

func TestEventualConsistencyClientRetriesRequestWithBody(t *testing.T) {
	var receivedBodies []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("ETag", "42")
			w.WriteHeader(http.StatusCreated)
			return
		}

		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		receivedBodies = append(receivedBodies, string(body))
		mu.Unlock()

		if r.Header.Get("If-Event-Reached") == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := httpclient.NewEventualConsistentClient(srv.Client())

	res, err := client.Do(mustRequest(t, http.MethodPost, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()

	req, err := http.NewRequest(http.MethodPut, srv.URL, strings.NewReader(`{"description":"foo"}`))
	if err != nil {
		t.Fatal(err)
	}

	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()

	if res.StatusCode != http.StatusNoContent {
		t.Errorf("expected status 204 after retry, got %d", res.StatusCode)
	}

	expected := []string{`{"description":"foo"}`, `{"description":"foo"}`}
	if len(receivedBodies) != len(expected) {
		t.Fatalf("expected bodies %q, got %q", expected, receivedBodies)
	}
	for i := range expected {
		if receivedBodies[i] != expected[i] {
			t.Errorf("request %d: expected body %q, got %q", i, expected[i], receivedBodies[i])
		}
	}
}

func TestEventualConsistencyClientDoesNotRetryUnrewindableBody(t *testing.T) {
	calls := 0

	client := httpclient.NewEventualConsistentClient(runnerFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method == http.MethodPost {
			return responseWithETag(http.StatusCreated, "42"), nil
		}
		return responseWithETag(http.StatusNotFound, ""), nil
	}))

	if _, err := client.Do(mustRequest(t, http.MethodPost, "http://api.test/v2/foo")); err != nil {
		t.Fatal(err)
	}

	// A plain io.Reader (as opposed to *strings.Reader, *bytes.Reader or
	// *bytes.Buffer) does not get a GetBody function from http.NewRequest.
	req, err := http.NewRequest(http.MethodPut, "http://api.test/v2/foo/1", io.MultiReader(strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}

	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("expected original 404 response, got %d", res.StatusCode)
	}
	if calls != 2 {
		t.Errorf("expected 2 requests (no retry), got %d", calls)
	}
}

type trackingBody struct {
	io.Reader
	closed bool
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

func TestEventualConsistencyClientClosesDiscardedResponse(t *testing.T) {
	var discarded *trackingBody

	client := httpclient.NewEventualConsistentClient(runnerFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost:
			return responseWithETag(http.StatusCreated, "42"), nil
		case r.Header.Get("If-Event-Reached") == "":
			res := responseWithETag(http.StatusNotFound, "")
			discarded = &trackingBody{Reader: strings.NewReader("not found")}
			res.Body = discarded
			return res, nil
		default:
			return responseWithETag(http.StatusOK, ""), nil
		}
	}))

	if _, err := client.Do(mustRequest(t, http.MethodPost, "http://api.test/v2/foo")); err != nil {
		t.Fatal(err)
	}

	original := mustRequest(t, http.MethodGet, "http://api.test/v2/foo/1")
	if _, err := client.Do(original); err != nil {
		t.Fatal(err)
	}

	if discarded == nil || !discarded.closed {
		t.Error("expected body of the discarded 404 response to be closed")
	}
	if original.Header.Get("If-Event-Reached") != "" {
		t.Error("expected the caller's request to stay unmodified by the retry")
	}
}

func TestEventualConsistencyClientIgnoresETagOfReads(t *testing.T) {
	var seen []string

	client := httpclient.NewEventualConsistentClient(runnerFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get("If-Event-Reached"))
		if r.Method == http.MethodGet {
			return responseWithETag(http.StatusOK, `"some-content-hash"`), nil
		}
		return responseWithETag(http.StatusCreated, ""), nil
	}))

	if _, err := client.Do(mustRequest(t, http.MethodGet, "http://api.test/v2/foo")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(mustRequest(t, http.MethodPost, "http://api.test/v2/foo")); err != nil {
		t.Fatal(err)
	}

	if seen[1] != "" {
		t.Errorf("expected no If-Event-Reached header after a GET, got %q", seen[1])
	}
}
