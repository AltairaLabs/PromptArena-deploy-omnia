package omnia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The workspace's session routes on Omnia's management API, reduced to what a
// scenario is built from. The bodies are Omnia's session records, passed
// through by the management API, so the field names are its session API's.

// maxMessagePage is the largest transcript page Omnia serves.
const maxMessagePage = 500

const paramLimit = "limit"

type sessionRow struct {
	ID                string          `json:"id"`
	AgentName         string          `json:"agentName"`
	CreatedAt         time.Time       `json:"createdAt"`
	MessageCount      int             `json:"messageCount"`
	Tags              []string        `json:"tags"`
	ArenaScenario     string          `json:"arenaScenario"`
	PromptPackName    string          `json:"promptPackName"`
	PromptPackVersion string          `json:"promptPackVersion"`
	PromptPackDigest  string          `json:"promptPackDigest"`
	EvalSummary       *sessionVerdict `json:"evalSummary"`
	// VirtualUserID is the pseudonym of the person the session belongs to: ""
	// when it belongs to nobody, nil when Omnia did not say.
	VirtualUserID *string `json:"virtualUserId"`
}

// sessionVerdict counts a session's eval results. Total less the other two is
// measurements, which reached no verdict.
type sessionVerdict struct {
	Total  int64 `json:"total"`
	Failed int64 `json:"failed"`
}

type sessionPage struct {
	Sessions []sessionRow `json:"sessions"`
	HasMore  bool         `json:"hasMore"`
}

type sessionMessage struct {
	ID          string            `json:"id"`
	Role        string            `json:"role"`
	Content     string            `json:"content"`
	Timestamp   time.Time         `json:"timestamp"`
	Metadata    map[string]string `json:"metadata"`
	ToolCallID  string            `json:"toolCallId"`
	SequenceNum int64             `json:"sequenceNum"`
	Artifacts   []sessionArtifact `json:"artifacts"`
}

type sessionArtifact struct {
	Type       string `json:"type"`
	MIMEType   string `json:"mimeType"`
	StorageURI string `json:"storageUri"`
	Filename   string `json:"filename"`
}

// sessionToolCall is one row of a call's life: the row that opened it holds
// its arguments, a later one with the same CallID its outcome.
type sessionToolCall struct {
	CallID       string          `json:"callId"`
	Name         string          `json:"name"`
	Arguments    json.RawMessage `json:"arguments"`
	Result       json.RawMessage `json:"result"`
	Status       string          `json:"status"`
	DurationMs   int64           `json:"durationMs"`
	ErrorMessage string          `json:"errorMessage"`
	Turn         int             `json:"turn"`
	SequenceNum  int64           `json:"sequenceNum"`
	CreatedAt    time.Time       `json:"createdAt"`
}

type sessionEvent struct {
	EventType   string          `json:"eventType"`
	Data        json.RawMessage `json:"data"`
	SequenceNum int64           `json:"sequenceNum"`
	Timestamp   time.Time       `json:"timestamp"`
}

type sessionEvalRow struct {
	EvalID    string          `json:"evalId"`
	EvalType  string          `json:"evalType"`
	Kind      string          `json:"kind"`
	Score     *float64        `json:"score"`
	Passed    *bool           `json:"passed"`
	Details   json.RawMessage `json:"details"`
	MessageID string          `json:"messageId"`
}

type transcriptPage struct {
	Messages  []sessionMessage  `json:"messages"`
	ToolCalls []sessionToolCall `json:"toolCalls"`
	HasMore   bool              `json:"hasMore"`
}

// sessionURL is the address of one session, or of what follows it in sub.
func (c *httpClient) sessionURL(id string, sub ...string) string {
	return strings.Join(append([]string{c.baseURL, "sessions", url.PathEscape(id)}, sub...), "/")
}

func (c *httpClient) listSessions(ctx context.Context, query url.Values) (*sessionPage, error) {
	var page sessionPage
	return &page, c.getJSON(ctx, c.baseURL+"/sessions?"+query.Encode(), &page)
}

func (c *httpClient) getSession(ctx context.Context, id string) (*sessionRow, error) {
	var body struct {
		Session sessionRow `json:"session"`
	}
	return &body.Session, c.getJSON(ctx, c.sessionURL(id), &body)
}

// sessionTranscript reads every page of a session's messages, with the tool
// calls each page carries.
func (c *httpClient) sessionTranscript(ctx context.Context, id string) (*transcriptPage, error) {
	query := url.Values{paramLimit: {strconv.Itoa(maxMessagePage)}, "include": {"toolCalls"}}
	var all transcriptPage
	var last int64
	for {
		var page transcriptPage
		if err := c.getJSON(ctx, c.sessionURL(id, "messages")+"?"+query.Encode(), &page); err != nil {
			return nil, err
		}
		all.Messages = append(all.Messages, page.Messages...)
		all.ToolCalls = append(all.ToolCalls, page.ToolCalls...)
		if !page.HasMore {
			return &all, nil
		}
		next := last
		if n := len(page.Messages); n > 0 {
			next = page.Messages[n-1].SequenceNum
		}
		if next <= last {
			return nil, fmt.Errorf("the transcript of session %q cannot be read past message %d: "+
				"its messages are not numbered", id, len(all.Messages))
		}
		last = next
		query.Set("after", strconv.FormatInt(last, 10))
	}
}

func (c *httpClient) sessionEvents(ctx context.Context, id string) ([]sessionEvent, error) {
	var events []sessionEvent
	err := c.getJSON(ctx, c.sessionURL(id, "events"), &events)
	return events, err
}

func (c *httpClient) sessionEvals(ctx context.Context, id string) ([]sessionEvalRow, error) {
	var body struct {
		Results []sessionEvalRow `json:"results"`
	}
	err := c.getJSON(ctx, c.sessionURL(id, "eval-results"), &body)
	return body.Results, err
}

// privacyNeverAskedFor reports whether the workspace has no privacy
// enforcement at all, which is the one case where Omnia checks nobody's
// choice before copying their words. The consent route says so in "assumed";
// every other answer, an outage included, is about a workspace that has it.
func (c *httpClient) privacyNeverAskedFor(ctx context.Context) (bool, error) {
	var body struct {
		Assumed string `json:"assumed"`
	}
	err := c.getJSON(ctx, c.baseURL+"/privacy/consent", &body)
	return err == nil && body.Assumed == "privacy-api-not-configured", err
}

// errNotJSON is a 2xx answer that is not the management API's.
var errNotJSON = errors.New("the answer was not JSON")

func (c *httpClient) getJSON(ctx context.Context, target string, out any) error {
	req, err := c.newRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // response body close
	if resp.StatusCode >= http.StatusBadRequest {
		return c.readError(resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%w: %v", errNotJSON, err)
	}
	return nil
}
