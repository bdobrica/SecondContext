package api

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bdobrica/SecondContext/internal/config"
	"github.com/bdobrica/SecondContext/internal/llm"
	"github.com/bdobrica/SecondContext/internal/models"
)

func TestCaptureOccurrenceIdentity(t *testing.T) {
	first := []llm.Message{{Role: "user", Content: "Alex agreed."}}
	expanded := append(append([]llm.Message{}, first...), llm.Message{Role: "assistant", Content: "Thanks"}, llm.Message{Role: "user", Content: "Alex agreed."})
	a := suppliedCaptureSources(first, "")
	b := suppliedCaptureSources(expanded, "")
	if len(a) != 1 || len(b) != 1 || a[0].Key == b[0].Key {
		t.Fatalf("occurrence identity: %#v %#v", a, b)
	}
	if suppliedCaptureSources(first, "another-session")[0].Key == a[0].Key {
		t.Fatal("sessions collapsed")
	}
	// Sliding older turns off the front of a client window must only emit the
	// latest user turn and keep its key stable across retries after front-trimming.
	turn3 := []llm.Message{
		{Role: "user", Content: "Turn 1"}, {Role: "assistant", Content: "Reply 1"},
		{Role: "user", Content: "Turn 2"}, {Role: "assistant", Content: "Reply 2"},
		{Role: "user", Content: "Turn 3"},
	}
	slidTurn4 := []llm.Message{
		{Role: "user", Content: "Turn 2"}, {Role: "assistant", Content: "Reply 2"},
		{Role: "user", Content: "Turn 3"}, {Role: "assistant", Content: "Reply 3"},
		{Role: "user", Content: "Turn 4"},
	}
	trimmedTurn4 := slidTurn4[2:]
	s3 := suppliedCaptureSources(turn3, "sess-1")
	s4 := suppliedCaptureSources(slidTurn4, "sess-1")
	s4Retry := suppliedCaptureSources(trimmedTurn4, "sess-1")
	if len(s3) != 1 || s3[0].Text != "Turn 3" || len(s4) != 1 || s4[0].Text != "Turn 4" {
		t.Fatalf("window sliding emitted historical turns: %#v %#v", s3, s4)
	}
	if len(s4Retry) != 1 || s4Retry[0].Key != s4[0].Key {
		t.Fatalf("front-trimmed retry changed latest key: %#v %#v", s4, s4Retry)
	}
	for _, nonUserTail := range [][]llm.Message{
		{{Role: "assistant", Content: "Alex agreed."}, {Role: "tool", Content: "Alex agreed."}},
		{{Role: "user", Content: "Alex agreed."}, {Role: "assistant", Content: "Calling tool"}, {Role: "tool", Content: "ok"}},
	} {
		if len(suppliedCaptureSources(nonUserTail, "")) != 0 {
			t.Fatalf("non-user tail captured: %#v", nonUserTail)
		}
	}
}

func TestDeriveCorrectedPeople(t *testing.T) {
	known := []contextPerson{{Name: "Alex Chen", Aliases: []string{"Lex"}}, {Name: "Alex Morgan"}, {Name: "Jordan"}}
	if got := deriveCorrectedPeople("Jordan prefers async reviews.", []string{"Alex Chen"}, known); !reflect.DeepEqual(got, []string{"Jordan"}) {
		t.Fatalf("expected Jordan, got %v", got)
	}
	if got := deriveCorrectedPeople("Sam prefers async reviews.", []string{"Alex Chen"}, known); len(got) != 0 {
		t.Fatalf("expected stale Alex Chen dropped, got %v", got)
	}
	if got := deriveCorrectedPeople("Alex Morgan prefers detailed reviews.", []string{"Alex Chen"}, known); !reflect.DeepEqual(got, []string{"Alex Morgan"}) {
		t.Fatalf("expected Alex Morgan, got %v", got)
	}
	if got := deriveCorrectedPeople("Alex Chen prefers detailed reviews.", []string{"Alex Chen"}, known); !reflect.DeepEqual(got, []string{"Alex Chen"}) {
		t.Fatalf("expected Alex Chen retained, got %v", got)
	}
}

func TestMemoryQdrantPayloadIncludesConfidenceAndExpiry(t *testing.T) {
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	payload := memoryQdrantPayload(models.MemoryItem{
		ID:           "mem-1",
		UserID:       "user-1",
		Summary:      "Alex prefers brief updates.",
		MemoryType:   "person_preference",
		People:       []string{"Alex"},
		Topics:       []string{"review"},
		Importance:   0.5,
		Utility:      0.5,
		BeliefImpact: 0.2,
		Confidence:   1.0,
		ExpiresAt:    &expires,
	})
	if payload["confidence"] != 1.0 || payload["importance"] != 0.5 || payload["utility"] != 0.5 || payload["belief_impact"] != 0.2 {
		t.Fatalf("missing numeric payload fields: %#v", payload)
	}
	if payload["expires_at"] != "2027-01-02T03:04:05Z" {
		t.Fatalf("unexpected expires_at encoding: %#v", payload["expires_at"])
	}
}

func TestMeetingComparisonTime(t *testing.T) {
	observed := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	if got, ok := meetingComparisonTime("2020-01-01", observed); !ok || !got.Equal(time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("historical meeting date: %v %v", got, ok)
	}
	if got, ok := meetingComparisonTime("2026-12-28", observed); !ok || !got.Equal(observed) {
		t.Fatalf("same-day meeting date should compare up to observed: %v %v", got, ok)
	}
	// 2026-12-28T23:30Z is 2026-12-29 08:30 in UTC+9; must not be rejected as future.
	tokyoMorningUTC := time.Date(2026, 12, 28, 23, 30, 0, 0, time.UTC)
	if got, ok := meetingComparisonTime("2026-12-29", tokyoMorningUTC); !ok || !got.Equal(tokyoMorningUTC) {
		t.Fatalf("UTC+ morning meeting rejected: %v %v", got, ok)
	}
	if _, ok := meetingComparisonTime("2099-01-01", observed); ok {
		t.Fatal("future meeting date unexpectedly accepted")
	}
	if _, ok := meetingComparisonTime("", observed); ok {
		t.Fatal("empty meeting date unexpectedly accepted")
	}
}

func TestLearningInspectorIsPublicButMemoryRequiresAuthentication(t *testing.T) {
	server := NewServerWithClient(testChatConfig(), testChatLogger(), nil, &fakeLLMClient{})
	for _, path := range []string{"/memory/inspector", "/memory/inspector.js"} {
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
			t.Fatalf("public shell: %d", w.Code)
		}
	}
	for _, path := range []string{"/memory/observations", "/memory/learning", "/memory/evidence?ids=11111111-1111-4111-8111-111111111111"} {
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 401 {
			t.Fatalf("private API exposed: %s: %d", path, w.Code)
		}
	}
}

func TestMemoryQdrantPayloadIncludesDefinitionAndData(t *testing.T) {
	payload := memoryQdrantPayload(models.MemoryItem{
		ID:         "mem-2",
		UserID:     "user-1",
		Summary:    "The user works at Bolt.",
		MemoryType: "personal_fact",
		Metadata:   json.RawMessage(`{"definition":"employer","data":{"company":"Bolt"}}`),
	})
	if payload["definition"] != "employer" {
		t.Fatalf("expected definition=employer, got %#v", payload["definition"])
	}
	data, ok := payload["data"].(map[string]any)
	if !ok || data["company"] != "Bolt" {
		t.Fatalf("expected data.company=Bolt, got %#v", payload["data"])
	}
}

func TestDedicatedLearningClientAndModelRouting(t *testing.T) {
	cfg := testChatConfig()
	cfg.OpenAI.ChatModel = "gpt-5"
	cfg.Learning = config.LearningConfig{
		Mode:  config.LearningModeEnabled,
		Model: "gpt-6-luna",
	}
	primary := &fakeLLMClient{}
	cheap := &fakeLLMClient{}
	server := NewServerWithClients(cfg, testChatLogger(), nil, primary, cheap)
	if server.learningModel() != "gpt-6-luna" {
		t.Fatalf("expected learningModel=gpt-6-luna, got %q", server.learningModel())
	}
	if server.learningClient() == server.llm {
		t.Fatalf("expected dedicated learning client to differ from primary llm client")
	}

	// Zero-value LearningConfig falls back to primary client and ChatModel.
	fallbackCfg := testChatConfig()
	fallbackCfg.OpenAI.ChatModel = "gpt-4.1-mini"
	fallbackServer := NewServerWithClient(fallbackCfg, testChatLogger(), nil, primary)
	if fallbackServer.learningModel() != "gpt-4.1-mini" {
		t.Fatalf("expected fallback model gpt-4.1-mini, got %q", fallbackServer.learningModel())
	}
	if fallbackServer.learningClient() != fallbackServer.llm {
		t.Fatalf("expected fallback learning client to share primary llm client")
	}
}

func TestTemporaryChatWireAndRetrievalControls(t *testing.T) {
	for _, raw := range []string{
		`{"model":"context-agent-1","messages":[{"role":"user","content":"hello"}],"temporary_chat":true}`,
		`{"model":"context-agent-1","messages":[{"role":"user","content":"hello"}],"metadata":{"temporary_chat":true}}`,
	} {
		var body map[string]json.RawMessage
		_ = json.Unmarshal([]byte(raw), &body)
		parsed, err := parseChatRequest(body)
		if err != nil {
			t.Fatal(err)
		}
		if !requestDisablesMemory(parsed.context) || requestDisablesKnowledge(parsed.context) {
			t.Fatal("temporary chat controls leaked into knowledge")
		}
		if _, ok := parsed.upstream.Body["temporary_chat"]; ok {
			t.Fatal("gateway control forwarded")
		}
	}
}
