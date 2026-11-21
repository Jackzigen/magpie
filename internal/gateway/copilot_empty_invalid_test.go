package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// copilotEmptyInvalid is GitHub Copilot's answer, with an empty message,
// for reasoning another backend sealed: the body #7410's reporter caught
// (a Codex conversation failed over to Copilot, replayed unchanged, 400
// with nothing said, no recovery; without the item 200 with the marker).
const copilotEmptyInvalid = `{"error":{"message":"","code":"invalid_request_body"}}`

// copilotRefuser is a Copilot-like Responses upstream: it answers a
// request that carries a reasoning item sealed elsewhere with the empty
// invalid_request_body of #7410, and one without it with the text asked
// for. It keeps every request's sealed reasoning.
type copilotRefuser struct {
	mu  sync.Mutex
	got [][]string
}

func (s *copilotRefuser) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var q struct {
		Input []sealedItem `json:"input"`
	}
	json.Unmarshal(b, &q)
	var got []string
	foreign := false
	for _, it := range q.Input {
		if it.Type == "reasoning" {
			got = append(got, it.Enc)
			foreign = foreign || it.Enc != "sealed-by-copilot"
		}
	}
	s.mu.Lock()
	s.got = append(s.got, got)
	s.mu.Unlock()
	if foreign {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		io.WriteString(w, copilotEmptyInvalid)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, sse(
		`data: {"type":"response.created","response":{"id":"c0","model":"gpt-6.2-sol"}}`,
		`data: {"type":"response.output_text.delta","delta":"the marker was said"}`,
		`data: {"type":"response.completed","response":{"id":"c1","usage":{"input_tokens":5,"output_tokens":2}}}`))
}

func (s *copilotRefuser) sent() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	s.got = nil
	return out
}

// A conversation sealed on Codex, moved to Copilot by failover, was
// refused there with an empty invalid_request_body that names nothing
// (#7410): no recovery ran, the turn failed, and it kept failing. Now the
// refusal is asked again on the same destination without the sealed items
// only when the request carries them; a later turn leaves them out up
// front, and a request that carries no seal at all goes as it came.
func TestCopilotEmptyInvalidRefusedSealAskedAgainWithout(t *testing.T) {
	fresh(t)
	refusedSeals.Lock()
	refusedSeals.m = map[string]sealsRefused{}
	refusedSeals.Unlock()

	// a Codex-like upstream that seals its reasoning and then fails over
	codex := &sealer{name: "codex"}
	copilot := &copilotRefuser{}
	for _, u := range []struct {
		id string
		h  http.Handler
	}{{"codexup", codex}, {"copilotup", copilot}} {
		up := httptest.NewServer(u.h)
		t.Cleanup(up.Close)
		if err := provider.Save(provider.Provider{ID: u.id, Name: "Test " + u.id, Key: "k-" + u.id, Models: []string{"gpt-6.2-sol"}, Responses: up.URL + "/v1"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := provider.SaveGroup(provider.Group{Name: "Failover", Members: []string{"codexup/gpt-6.2-sol", "copilotup/gpt-6.2-sol"}, Routing: provider.Ordered}); err != nil {
		t.Fatal(err)
	}
	s := New()
	turn := func(items ...string) (int, string) {
		t.Helper()
		in := `{"type":"message","role":"user","content":[{"type":"input_text","text":"what was the marker"}]}`
		for _, it := range items {
			in += "," + it
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"group/failover","stream":true,"input":[`+in+`]}`))
		req.Header.Set("session_id", "thread-7410")
		s.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	reasoning := func(by string) string {
		return `{"type":"reasoning","id":"rs_` + by + `","summary":[],"encrypted_content":"sealed-by-` + by + `"}`
	}
	call := func(id string) string {
		return `{"type":"function_call","call_id":"` + id + `","name":"shell","arguments":"{}"},{"type":"function_call_output","call_id":"` + id + `","output":"ok"}`
	}

	// Codex answers and seals
	if code, body := turn(); code != 200 || !strings.Contains(body, "from codex") {
		t.Fatalf("first: %d %s", code, body)
	}
	// failover: Codex down, Copilot takes the conversation with Codex's
	// sealed reasoning, refuses it with the empty body, is asked again
	// without it, and answers
	codex.down = true
	code, body := turn(reasoning("codex"), call("c1"))
	if code != 200 || !strings.Contains(body, "the marker was said") {
		t.Fatalf("after the switch: %d %s", code, body)
	}
	if got := copilot.sent(); len(got) != 2 || len(got[0]) != 1 || len(got[1]) != 0 {
		t.Fatalf("copilot was sent %q", got)
	}

	// the next turn doesn't hit the refusal again: the seal is left out
	// up front
	code, body = turn(reasoning("codex"), call("c1"), reasoning("codex"), call("c2"))
	if code != 200 || !strings.Contains(body, "the marker was said") {
		t.Fatalf("next turn: %d %s", code, body)
	}
	if got := copilot.sent(); len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("copilot was then sent %q", got)
	}
}
