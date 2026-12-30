package costnative

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The endpoint answers in the format of the request, so an export sent as protobuf came back as bytes no JSON
// decoder reads.
func TestSendAIUsageMetricsReadsWhatTheAPIAnswersAnExport(t *testing.T) {
	export := AIUsageMetricsExport{ResourceMetrics: &[]map[string]any{{"resource": map[string]any{"attributes": []any{}}}}}
	for name, tc := range map[string]struct {
		answer  string
		partial bool
	}{
		"counted in full":   {`{}`, false},
		"counted in part":   {`{"partialSuccess":{"rejectedDataPoints":"2","errorMessage":"2 are older than seven days"}}`, true},
		"nothing left over": {`{"partialSuccess":null}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			var sent map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q", got)
				}
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.answer)
			}))
			t.Cleanup(srv.Close)

			answer, err := newTestClient(t, "key", WithBaseURL(srv.URL)).SendAIUsageMetrics(context.Background(), export)
			if err != nil {
				t.Fatal(err)
			}
			if (answer.PartialSuccess != nil) != tc.partial {
				t.Errorf("PartialSuccess = %+v", answer.PartialSuccess)
			}
			if metrics, _ := sent["resourceMetrics"].([]any); len(metrics) != 1 {
				t.Errorf("sent %v", sent)
			}
		})
	}
}

func TestAnUploadThatCannotArriveIsRefusedBeforeItIsSent(t *testing.T) {
	url, got := headerServer(t)
	c := newTestClient(t, "key", WithBaseURL(url))
	for name, files := range map[string][]UploadFile{
		"no file":             nil,
		"a file without name": {{Name: "costs.csv", Content: strings.NewReader("a")}, {Content: strings.NewReader("b")}},
		"a file without data": {{Name: "costs.csv"}},
	} {
		if _, err := c.UploadCustomCosts(context.Background(), "prv_1", files); err == nil || !strings.HasPrefix(err.Error(), "costnative: ") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(*got) != 0 {
		t.Errorf("%d requests were sent", len(*got))
	}
}
