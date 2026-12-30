package omnia

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/promptarena/v2/deploy"
)

const (
	testSessionsPath = "/api/v1/workspaces/demo/sessions"
	testConsentPath  = "/api/v1/workspaces/demo/privacy/consent"

	// The two answers the consent route gives without asking a privacy
	// service, as Omnia's management API sends them.
	consentNeverAskedFor = `{"grants":["learning:conversations"],"defaults":[],"denied":[],` +
		`"assumed":"privacy-api-not-configured"}`
	consentOutage = `{"grants":[],"defaults":[],"denied":["learning:conversations"],` +
		`"assumed":"privacy-api-unavailable"}`
)

// stubAnswer is one canned response of a stubOmnia.
type stubAnswer struct {
	status int
	body   string
}

// stubOmnia is a management API that serves canned bodies by path and records
// every request. A path it does not know is Omnia's 404.
type stubOmnia struct {
	*httptest.Server
	answers map[string]func(q url.Values) stubAnswer
	seen    []*http.Request
}

func newStubOmnia(t *testing.T) *stubOmnia {
	t.Helper()
	s := &stubOmnia{answers: map[string]func(url.Values) stubAnswer{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.seen = append(s.seen, r)
		a := stubAnswer{http.StatusNotFound, `{"error":"Not Found","message":"no such workspace"}`}
		if f, ok := s.answers[r.URL.Path]; ok {
			a = f(r.URL.Query())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *stubOmnia) on(path, body string) {
	s.answers[path] = func(url.Values) stubAnswer { return stubAnswer{http.StatusOK, body} }
}

func (s *stubOmnia) onStatus(path string, status int, body string) {
	s.answers[path] = func(url.Values) stubAnswer { return stubAnswer{status, body} }
}

// session serves one session with the given row and transcript page, and no
// events or evals.
func (s *stubOmnia) session(id, row, messages string) {
	base := testSessionsPath + "/" + id
	s.on(base, `{"session":`+row+`}`)
	s.on(base+"/messages", messages)
	s.on(base+"/events", `[]`)
	s.on(base+"/eval-results", `{"results":[]}`)
}

func (s *stubOmnia) config() string {
	return fmt.Sprintf(`{"api_endpoint":%q,"workspace":"demo","api_token":"tok"}`, s.URL)
}

// asked reports whether any request reached path.
func (s *stubOmnia) asked(path string) bool {
	for _, r := range s.seen {
		if r.URL.Path == path {
			return true
		}
	}
	return false
}

func listFrom(t *testing.T, s *stubOmnia, req deploy.ListSessionsRequest) *deploy.ListSessionsResponse {
	t.Helper()
	req.DeployConfig = s.config()
	resp, err := NewProvider().ListSessions(context.Background(), &req)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	return resp
}

func getFrom(s *stubOmnia, id string) (*deploy.SessionDetail, error) {
	resp, err := NewProvider().GetSession(context.Background(),
		&deploy.GetSessionRequest{DeployConfig: s.config(), SessionID: id})
	if err != nil {
		return nil, err
	}
	return &resp.Session, nil
}

func mustGet(t *testing.T, s *stubOmnia, id string) *deploy.SessionDetail {
	t.Helper()
	d, err := getFrom(s, id)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return d
}

func messagesOf(t *testing.T, d *deploy.SessionDetail) []types.Message {
	t.Helper()
	var msgs []types.Message
	if err := json.Unmarshal(d.Messages, &msgs); err != nil {
		t.Fatalf("messages are not types.Message: %v", err)
	}
	return msgs
}

func ids(sessions []deploy.SessionSummary) []string {
	out := []string{}
	for i := range sessions {
		out = append(out, sessions[i].ID)
	}
	return out
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error mentioning %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not mention %q", err, p)
		}
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestListSessions_FailedFilterReachesOmniaAndRowsAreMapped(t *testing.T) {
	s := newStubOmnia(t)
	s.on(testSessionsPath, `{"sessions":[{
		"id":"s1","agentName":"support","createdAt":"2026-12-01T10:00:00Z","messageCount":4,
		"tags":["channel:web"],"virtualUserId":"vu-1","arenaScenario":"refund","status":"completed",
		"evalSummary":{"total":2,"passed":1,"failed":1}}],"total":-1,"hasMore":false}`)

	resp := listFrom(t, s, deploy.ListSessionsRequest{FilterPassed: ptrTo(false), FilterEvalType: "llm_judge"})

	q := s.seen[0].URL.Query()
	if q.Get("passed") != "false" || q.Get("evalType") != "llm_judge" || q.Get("limit") != "100" {
		t.Errorf("filters sent = %v", q)
	}
	if got := s.seen[0].Header.Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Authorization = %q", got)
	}
	if len(resp.Sessions) != 1 || resp.NextCursor != "" {
		t.Fatalf("resp = %+v", resp)
	}
	got := resp.Sessions[0]
	if got.ID != "s1" || got.ProviderID != "support" || got.ScenarioID != "refund" || got.TurnCount != 4 ||
		!got.HasFailures || !reflect.DeepEqual(got.Tags, []string{"channel:web"}) ||
		got.Timestamp.Format("2006-01-02") != "2026-12-01" {
		t.Errorf("summary = %+v", got)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "vu-1") {
		t.Errorf("the summary names the session's user: %s", raw)
	}
}

func TestListSessions_MeasurementsAloneAreNotFailures(t *testing.T) {
	s := newStubOmnia(t)
	s.on(testSessionsPath, `{"sessions":[{"id":"s1","evalSummary":{"total":3,"passed":0,"failed":0}}]}`)
	if got := listFrom(t, s, deploy.ListSessionsRequest{}).Sessions[0]; got.HasFailures {
		t.Errorf("a session with no negative verdict was marked failing: %+v", got)
	}
}

func TestListSessions_PagesOverAFixedWindow(t *testing.T) {
	s := newStubOmnia(t)
	s.answers[testSessionsPath] = func(q url.Values) stubAnswer {
		if q.Get("offset") == "2" {
			return stubAnswer{200, `{"sessions":[{"id":"s3","createdAt":"2026-12-01T08:00:00Z"}],"hasMore":false}`}
		}
		return stubAnswer{200, `{"sessions":[{"id":"s1","createdAt":"2026-12-01T10:00:00.5Z"},
			{"id":"s2","createdAt":"2026-12-01T09:00:00Z"}],"hasMore":true}`}
	}
	first := listFrom(t, s, deploy.ListSessionsRequest{Limit: 2})
	if first.NextCursor == "" {
		t.Fatal("no cursor although more sessions follow")
	}
	second := listFrom(t, s, deploy.ListSessionsRequest{Limit: 2, Cursor: first.NextCursor})
	if got := append(ids(first.Sessions), ids(second.Sessions)...); !reflect.DeepEqual(got, []string{"s1", "s2", "s3"}) {
		t.Errorf("sessions = %v", got)
	}
	if second.NextCursor != "" {
		t.Errorf("cursor after the last page = %q", second.NextCursor)
	}
	// A session recorded between the two calls must not shift the second
	// page, so it stops just past the newest session of the first.
	if got := s.seen[1].URL.Query().Get("to"); got != "2026-12-01T10:00:00.500001Z" {
		t.Errorf("second page's upper bound = %q", got)
	}
}

func TestListSessions_StopsWhereOmniaStopsPaging(t *testing.T) {
	s := newStubOmnia(t)
	s.on(testSessionsPath, `{"sessions":[{"id":"s1","createdAt":"2026-12-01T10:00:00Z"}],"hasMore":true}`)
	_, err := NewProvider().ListSessions(context.Background(), &deploy.ListSessionsRequest{
		DeployConfig: s.config(), Cursor: "10000/2026-12-01T10:00:00Z"})
	wantErr(t, err, "10000", "narrow")
}

func TestListSessions_RejectsAForeignCursor(t *testing.T) {
	s := newStubOmnia(t)
	for _, cursor := range []string{"nonsense", "-1/2026-12-01T10:00:00Z", "5/yesterday"} {
		_, err := NewProvider().ListSessions(context.Background(), &deploy.ListSessionsRequest{
			DeployConfig: s.config(), Cursor: cursor})
		wantErr(t, err, "cursor")
	}
}

func TestListSessions_ExpectationKeepsBelowBoundAndNeverMeasured(t *testing.T) {
	s := newStubOmnia(t)
	s.on(testSessionsPath, `{"sessions":[
		{"id":"low","evalSummary":{"total":1,"passed":0,"failed":0}},
		{"id":"good","evalSummary":{"total":1,"passed":0,"failed":0}},
		{"id":"other","evalSummary":{"total":1,"passed":1,"failed":0}},
		{"id":"never","evalSummary":{"total":0,"passed":0,"failed":0}}]}`)
	row := `{"results":[{"evalId":%q,"evalType":"llm_judge","kind":"eval","score":%v,"passed":null}]}`
	s.on(testSessionsPath+"/low/eval-results", fmt.Sprintf(row, "faithfulness", 0.4))
	s.on(testSessionsPath+"/good/eval-results", fmt.Sprintf(row, "faithfulness", 0.9))
	s.on(testSessionsPath+"/other/eval-results", fmt.Sprintf(row, "tone", 0.1))

	resp := listFrom(t, s, deploy.ListSessionsRequest{
		FilterPassed: ptrTo(false),
		Expectations: []deploy.SessionExpectation{{EvalID: "faithfulness", Min: ptrTo(0.8)}},
	})

	if got := ids(resp.Sessions); !reflect.DeepEqual(got, []string{"low", "other", "never"}) {
		t.Errorf("sessions = %v", got)
	}
	for _, sess := range resp.Sessions {
		if !sess.HasFailures {
			t.Errorf("%s violates the expectation but is not marked failing", sess.ID)
		}
	}
	// A measurement has no verdict, so asking Omnia for failed verdicts would
	// have hidden every one of these.
	if s.seen[0].URL.Query().Has("passed") {
		t.Error("passed=false was sent alongside an expectation")
	}
	if s.asked(testSessionsPath + "/never/eval-results") {
		t.Error("asked for the evals of a session that has none")
	}
}

func TestGetSession_ToolCallsAreReattachedWhereTheyHappened(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","agentName":"support","createdAt":"2026-12-01T10:00:00Z","virtualUserId":"",
		"promptPackName":"support-pack","promptPackVersion":"1.2.0","promptPackDigest":"sha256:abc"}`,
		`{"messages":[
			{"id":"m0","role":"system","content":"You help.","sequenceNum":1},
			{"id":"m1","role":"user","content":"Refund order 7","sequenceNum":2},
			{"id":"m2","role":"assistant","content":"Done.","sequenceNum":9}],
		 "toolCalls":[
			{"callId":"c1","name":"get_order","arguments":{"id":7},"status":"pending","turn":1,"sequenceNum":3},
			{"callId":"c2","name":"get_policy","status":"pending","turn":1,"sequenceNum":4},
			{"callId":"c1","name":"get_order","status":"success","result":"{\"total\":20}","durationMs":12,
			 "turn":1,"sequenceNum":5},
			{"callId":"c2","name":"get_policy","status":"success","result":{"days":30},"turn":1,"sequenceNum":6},
			{"callId":"c3","name":"refund","arguments":{"id":7},"status":"pending","turn":2,"sequenceNum":7},
			{"callId":"c3","name":"refund","status":"denied","errorMessage":"over the limit","turn":2,"sequenceNum":8}],
		 "hasMore":false}`)

	d := mustGet(t, s, "s1")
	msgs := messagesOf(t, d)

	var shape []string
	for i := range msgs {
		line := msgs[i].Role
		for _, c := range msgs[i].ToolCalls {
			line += " call:" + c.ID + string(c.Args)
		}
		if r := msgs[i].ToolResult; r != nil {
			line += " result:" + r.ID + ":" + r.Name + ":" + r.GetTextContent() + r.Error
		}
		shape = append(shape, line)
	}
	want := []string{
		"system", "user",
		`assistant call:c1{"id":7} call:c2{}`,
		`tool result:c1:get_order:{"total":20}`,
		`tool result:c2:get_policy:{"days":30}`,
		`assistant call:c3{"id":7}`,
		"tool result:c3:refund:over the limit",
		"assistant",
	}
	if !reflect.DeepEqual(shape, want) {
		t.Errorf("transcript =\n%s\nwant\n%s", strings.Join(shape, "\n"), strings.Join(want, "\n"))
	}
	if d.Pack == nil || *d.Pack != (deploy.SessionPack{Name: "support-pack", Version: "1.2.0", Digest: "sha256:abc"}) {
		t.Errorf("pack = %+v", d.Pack)
	}
	if d.TurnCount != len(msgs) || d.ProviderID != "support" {
		t.Errorf("summary = %+v", d.SessionSummary)
	}
	if !strings.Contains(s.seen[1].URL.RawQuery, "include=toolCalls") {
		t.Errorf("tool calls were not asked for: %q", s.seen[1].URL.RawQuery)
	}
}

func TestGetSession_UnsequencedToolCallsArePlacedByTime(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[
		{"id":"m1","role":"user","content":"a","timestamp":"2026-12-01T10:00:00Z"},
		{"id":"m2","role":"assistant","content":"b","timestamp":"2026-12-01T10:00:09Z"}],
		"toolCalls":[{"callId":"c1","name":"look","status":"pending","createdAt":"2026-12-01T10:00:03Z"}]}`)
	msgs := messagesOf(t, mustGet(t, s, "s1"))
	if len(msgs) != 3 || len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].Name != "look" {
		t.Errorf("messages = %+v", msgs)
	}
}

func TestGetSession_ToolResultMessagesAreNotDuplicated(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[
		{"id":"m1","role":"user","content":"where am I","sequenceNum":1},
		{"id":"m2","role":"system","content":"declined","toolCallId":"c1","sequenceNum":3,
		 "metadata":{"type":"tool_result","is_error":"true"}},
		{"id":"m3","role":"assistant","content":"ok","sequenceNum":5}],
		"toolCalls":[
		{"callId":"c1","name":"locate","arguments":{},"status":"pending","sequenceNum":2},
		{"callId":"c1","name":"locate","status":"error","errorMessage":"declined","sequenceNum":4}]}`)
	msgs := messagesOf(t, mustGet(t, s, "s1"))
	if len(msgs) != 4 {
		t.Fatalf("want user, call, result, reply; got %+v", msgs)
	}
	r := msgs[2].ToolResult
	if msgs[2].Role != "tool" || r == nil || r.ID != "c1" || r.Name != "locate" || r.Error != "declined" {
		t.Errorf("result = %+v", msgs[2])
	}
}

func TestGetSession_OlderToolCallMessagesAndBookkeepingRows(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[
		{"id":"m1","role":"user","content":"hi","sequenceNum":1},
		{"id":"m2","role":"assistant","content":"{\"name\":\"look\",\"arguments\":{\"a\":1}}","toolCallId":"c1",
		 "sequenceNum":2,"metadata":{"type":"tool_call"}},
		{"id":"m3","role":"system","content":"found","toolCallId":"c1","sequenceNum":3,
		 "metadata":{"type":"tool_result"}},
		{"id":"m4","role":"system","content":"{\"latencyMs\":4}","sequenceNum":4,"metadata":{"type":"message_updated"}},
		{"id":"m5","role":"assistant","content":"there","sequenceNum":5}]}`)
	msgs := messagesOf(t, mustGet(t, s, "s1"))
	if len(msgs) != 4 {
		t.Fatalf("want user, call, result, reply; got %+v", msgs)
	}
	if c := msgs[1].ToolCalls; len(c) != 1 || c[0].ID != "c1" || c[0].Name != "look" || string(c[0].Args) != `{"a":1}` ||
		msgs[1].Content != "" {
		t.Errorf("call = %+v", msgs[1])
	}
	if r := msgs[2].ToolResult; r == nil || r.GetTextContent() != "found" || r.Name != "look" || r.Error != "" {
		t.Errorf("result = %+v", msgs[2])
	}
}

func TestGetSession_ArtifactsAreStorageReferences(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[{"id":"m1","role":"user","content":"read this",
		"artifacts":[
		{"type":"image","mimeType":"image/png","storageUri":"omnia://sessions/s1/media/a","filename":"a.png"},
		{"type":"file","mimeType":"text/csv","storageUri":"omnia://sessions/s1/media/b"}]}]}`)
	parts := messagesOf(t, mustGet(t, s, "s1"))[0].Parts
	if len(parts) != 3 || parts[0].Text == nil || *parts[0].Text != "read this" {
		t.Fatalf("parts = %+v", parts)
	}
	img, file := parts[1], parts[2]
	if img.Type != "image" || img.Media.MIMEType != "image/png" || img.Media.Filename != "a.png" ||
		*img.Media.StorageReference != "omnia://sessions/s1/media/a" {
		t.Errorf("image = %+v", img.Media)
	}
	if file.Type != "document" || *file.Media.StorageReference != "omnia://sessions/s1/media/b" {
		t.Errorf("file = %s %+v", file.Type, file.Media)
	}
}

func TestGetSession_ReadsEveryPageOfTheTranscript(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, "")
	s.answers[testSessionsPath+"/s1/messages"] = func(q url.Values) stubAnswer {
		if q.Get("after") == "2" {
			return stubAnswer{200, `{"messages":[{"id":"m3","role":"user","content":"c","sequenceNum":3}],"hasMore":false}`}
		}
		return stubAnswer{200, `{"messages":[{"id":"m1","role":"user","content":"a","sequenceNum":1},
			{"id":"m2","role":"assistant","content":"b","sequenceNum":2}],"hasMore":true}`}
	}
	if msgs := messagesOf(t, mustGet(t, s, "s1")); len(msgs) != 3 || msgs[2].Content != "c" {
		t.Errorf("messages = %+v", msgs)
	}
}

func TestGetSession_APageThatDoesNotAdvanceIsAnError(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`,
		`{"messages":[{"id":"m1","role":"user","content":"a"}],"hasMore":true}`)
	_, err := getFrom(s, "s1")
	wantErr(t, err, "transcript", "s1")
}

func TestGetSession_EvalsKeepTheirVerdictsAndUserTurns(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[
		{"id":"m0","role":"system","content":"p","sequenceNum":1},
		{"id":"m1","role":"user","content":"a","sequenceNum":2},
		{"id":"m2","role":"assistant","content":"b","sequenceNum":4},
		{"id":"m3","role":"user","content":"c","sequenceNum":5},
		{"id":"m4","role":"assistant","content":"d","sequenceNum":6}],
		"toolCalls":[{"callId":"c1","name":"look","status":"pending","sequenceNum":3}]}`)
	s.on(testSessionsPath+"/s1/eval-results", `{"results":[
		{"evalId":"faithfulness","evalType":"llm_judge","kind":"eval","score":0.6,"passed":null,"messageId":"m4",
		 "details":{"reason":"partly"}},
		{"evalId":"polite","evalType":"contains","kind":"assertion","passed":false,"messageId":"m2"},
		{"evalId":"resolved","evalType":"llm_judge","kind":"eval","score":1,"messageId":"gone","details":"free text"}]}`)

	d := mustGet(t, s, "s1")
	if len(d.Evals) != 3 {
		t.Fatalf("evals = %+v", d.Evals)
	}
	faith, polite, resolved := d.Evals[0], d.Evals[1], d.Evals[2]
	if faith.Passed != nil || *faith.Score != 0.6 || *faith.Turn != 1 || faith.Kind != "eval" ||
		faith.Type != "llm_judge" || faith.Details["reason"] != "partly" {
		t.Errorf("a measurement must keep its score and gain no verdict: %+v", faith)
	}
	if polite.Passed == nil || *polite.Passed || *polite.Turn != 0 || polite.Score != nil {
		t.Errorf("assertion = %+v", polite)
	}
	if resolved.Turn != nil || resolved.Details != nil {
		t.Errorf("an eval of an unknown message is about the conversation: %+v", resolved)
	}
	if !d.HasFailures {
		t.Error("a failed verdict did not mark the session failing")
	}
}

func TestGetSession_WorkflowTransitions(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[
		{"id":"m1","role":"user","content":"a","sequenceNum":1},
		{"id":"m2","role":"assistant","content":"b","sequenceNum":3},
		{"id":"m3","role":"user","content":"c","sequenceNum":4}]}`)
	s.on(testSessionsPath+"/s1/events", `[
		{"eventType":"pipeline.started","sequenceNum":2},
		{"eventType":"workflow.transitioned","sequenceNum":5,
		 "data":{"from_state":"billing","to_state":"done","event":"paid","prompt_task":"wrap_up"}},
		{"eventType":"workflow.transitioned","sequenceNum":2,
		 "data":{"from_state":"intake","to_state":"billing","event":"needs_refund","prompt_task":"refund"}}]`)
	got := mustGet(t, s, "s1").Workflow
	want := &deploy.SessionWorkflow{EntryState: "intake", Transitions: []deploy.SessionTransition{
		{From: "intake", To: "billing", Event: "needs_refund", PromptTask: "refund", MessageIndex: 0},
		{From: "billing", To: "done", Event: "paid", PromptTask: "wrap_up", MessageIndex: 2},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("workflow = %+v, want %+v", got, want)
	}
}

func TestGetSession_NoWorkflowOrPackIsNil(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":""}`, `{"messages":[]}`)
	d := mustGet(t, s, "s1")
	if d.Workflow != nil || d.Pack != nil || string(d.Messages) != "[]" {
		t.Errorf("detail = %+v messages %s", d, d.Messages)
	}
}

// A scenario copies a person's words into a repository. Omnia asks their
// privacy choice first and the adapter cannot, so it serves a person's session
// only where Omnia would not ask either.
func TestGetSession_PersonsSessionNeedsAWorkspaceWithoutPrivacy(t *testing.T) {
	const person = `{"id":"s1","virtualUserId":"vu-1"}`
	page := `{"messages":[{"id":"m1","role":"user","content":"my secret"}]}`
	tests := []struct {
		name    string
		row     string
		status  int
		consent string
		served  bool
	}{
		{"privacy never asked for", person, 200, consentNeverAskedFor, true},
		{"privacy asked for but down", person, 200, consentOutage, false},
		{"privacy service answered", person, 200, `{"grants":[],"defaults":[],"denied":[]}`, false},
		{"caller has no identity", person, 400, `{"error":"userId is required"}`, false},
		{"caller may not ask", person, 403, `{"error":"Forbidden"}`, false},
		{"user field missing", `{"id":"s1"}`, 200, consentOutage, false},
		{"no person", `{"id":"s1","virtualUserId":""}`, 200, consentOutage, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStubOmnia(t)
			s.session("s1", tt.row, page)
			s.onStatus(testConsentPath, tt.status, tt.consent)
			d, err := getFrom(s, "s1")
			if tt.served {
				if err != nil || !strings.Contains(string(d.Messages), "my secret") {
					t.Fatalf("session not served: %v", err)
				}
				return
			}
			wantErr(t, err, "s1", "privacy")
			if s.asked(testSessionsPath + "/s1/messages") {
				t.Error("the transcript was read before the session was cleared")
			}
		})
	}
}

func TestGetSession_ProtectedRunIsRefused(t *testing.T) {
	s := newStubOmnia(t)
	s.session("s1", `{"id":"s1","virtualUserId":"","tags":["visibility:protected"]}`, `{"messages":[]}`)
	_, err := getFrom(s, "s1")
	wantErr(t, err, "s1", "protected")
	if s.asked(testSessionsPath + "/s1/messages") {
		t.Error("a protected transcript was read")
	}
}

func TestSessions_ErrorsSayWhatToDo(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		category string
		want     []string
	}{
		{"token refused", 401, `{"error":"unauthenticated"}`, ErrCategoryPermission,
			[]string{"401", "promptarena deploy login"}},
		{"no permission", 403, `{"error":"Forbidden","message":"sessions.read is required"}`, ErrCategoryPermission,
			[]string{"403", "sessions.read is required", "demo"}},
		{"unknown workspace", 404, `{"error":"Not Found"}`, ErrCategoryNotFound, []string{"404", `"demo"`, "workspace"}},
		{"no session store", 503, `{"error":"Session API not configured","detail":"group default is not ready",
			"sessions":[]}`, ErrCategoryNetwork, []string{"503", "group default is not ready"}},
		{"not the API", 200, `<html>sign in</html>`, ErrCategoryConfiguration, []string{"JSON", "api_endpoint"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStubOmnia(t)
			s.onStatus(testSessionsPath, tt.status, tt.body)
			_, err := NewProvider().ListSessions(context.Background(),
				&deploy.ListSessionsRequest{DeployConfig: s.config()})
			wantErr(t, err, tt.want...)
			if de := IsDeployError(err); de == nil || de.Category != tt.category {
				t.Errorf("category of %v, want %s", de, tt.category)
			}
		})
	}
}

func TestSessions_UnreachableEndpoint(t *testing.T) {
	s := newStubOmnia(t)
	cfg := s.config()
	s.Close()
	_, err := NewProvider().ListSessions(context.Background(), &deploy.ListSessionsRequest{DeployConfig: cfg})
	wantErr(t, err, "connection refused", "api_endpoint")
	if strings.Contains(err.Error(), "tok") {
		t.Errorf("the error carries the token: %v", err)
	}
}

func TestSessions_ConfigMustNameTheWorkspace(t *testing.T) {
	t.Setenv(envAPIToken, "")
	_, err := NewProvider().ListSessions(context.Background(), &deploy.ListSessionsRequest{DeployConfig: `{}`})
	wantErr(t, err, "api_endpoint", "workspace", "api_token")
	_, err = NewProvider().GetSession(context.Background(), &deploy.GetSessionRequest{DeployConfig: `nope`})
	wantErr(t, err, "invalid config JSON")
}

func TestGetSession_UnknownSessionAndEscapedID(t *testing.T) {
	s := newStubOmnia(t)
	_, err := getFrom(s, "../providers")
	wantErr(t, err, "../providers", "404")
	if got := s.seen[0].URL.EscapedPath(); got != testSessionsPath+"/..%2Fproviders" {
		t.Errorf("path = %q", got)
	}
}
