package live

import (
	"cmp"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// Both APIs answer with a short first page unless a request asks for more: 20
// models at Anthropic and 50 at Gemini, 1000 at most.
func TestALongModelListIsReadToTheEnd(t *testing.T) {
	const count = 60
	page := func(r *http.Request, param, byDefault string) int {
		size, _ := strconv.Atoi(cmp.Or(r.URL.Query().Get(param), byDefault))
		return min(size, count)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := `{"has_more":true,"data":[`
		size, format := page(r, "limit", "20"), `{"id":"model-%d"}`
		if r.URL.Path == "/v1beta/models" {
			answer = `{"nextPageToken":"next","models":[`
			size, format = page(r, "pageSize", "50"), `{"name":"models/model-%d","supportedGenerationMethods":["generateContent"]}`
		}
		for i := range size {
			if i > 0 {
				answer += ","
			}
			answer += fmt.Sprintf(format, i)
		}
		_, _ = w.Write([]byte(answer + "]}"))
	}))
	defer server.Close()

	for provider, env := range map[string]map[string]string{
		"anthropic": {"ANTHROPIC_API_KEY": "synthetic-key-1234567890", "ANTHROPIC_BASE_URL": server.URL},
		"gemini":    {"GEMINI_API_KEY": "synthetic-key-1234567890", "GEMINI_BASE_URL": server.URL},
	} {
		if entries, err := Fetch(provider, env); err != nil || len(entries) != count {
			t.Errorf("%s: %d of %d models were listed: %v", provider, len(entries), count, err)
		}
	}
}
