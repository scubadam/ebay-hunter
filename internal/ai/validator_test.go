package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStripHTMLAndParseJSON(t *testing.T) {
	cleaned := StripHTML("<div><h1>Corsair RAM</h1><script>evil()</script><p>2x16GB &amp; 3600MHz</p></div>")
	if cleaned != "Corsair RAM 2x16GB & 3600MHz" {
		t.Fatalf("unexpected cleaned HTML: %q", cleaned)
	}

	raw := "```json\n{\"verdict\":\"REJECT\",\"confidence\":92,\"summary\":\"Sticker shows CL18 not CL16.\",\"red_flags\":[\"CL18 timings\"],\"estimated_condition\":\"Used\"}\n```"
	res, err := parseValidationJSON(raw)
	if err != nil {
		t.Fatalf("parseValidationJSON: %v", err)
	}
	if res.Verdict != VerdictReject || res.Confidence != 92 || len(res.RedFlags) != 1 {
		t.Fatalf("unexpected parsed result: %+v", res)
	}
}

func TestGeminiAndOllamaProviders(t *testing.T) {
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"parts": []map[string]any{
							{"text": `{"verdict":"clean","confidence":88,"summary":"Looks genuine NOS.","red_flags":[],"estimated_condition":"New on sprue"}`},
						},
					},
				},
			},
		})
	}))
	defer geminiSrv.Close()

	g := NewGeminiValidator("test-key", "gemini-2.5-flash", 0.1, geminiSrv.Client())
	g.SetBaseURL(geminiSrv.URL)

	res, err := g.Validate(context.Background(), ListingInput{
		WatchName: "Warhammer",
		Title:     "Redemptor Dreadnought NOS",
	})
	if err != nil {
		t.Fatalf("gemini validate: %v", err)
	}
	if res.Verdict != VerdictClean || res.Confidence != 88 {
		t.Fatalf("unexpected gemini result: %+v", res)
	}

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{
				"content": `{"verdict":"caution","confidence":75,"summary":"Painted model, check joints.","red_flags":["Painted"],"estimated_condition":"Used"}`,
			},
		})
	}))
	defer ollamaSrv.Close()

	o := NewOllamaValidator(ollamaSrv.URL, "qwen2.5vl:7b", 0.1, ollamaSrv.Client())
	res, err = o.Validate(context.Background(), ListingInput{
		WatchName: "Warhammer",
		Title:     "Redemptor Dreadnought painted",
	})
	if err != nil {
		t.Fatalf("ollama validate: %v", err)
	}
	if res.Verdict != VerdictCaution || len(res.RedFlags) != 1 {
		t.Fatalf("unexpected ollama result: %+v", res)
	}
}
