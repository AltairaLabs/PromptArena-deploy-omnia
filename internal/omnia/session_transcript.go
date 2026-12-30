package omnia

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/promptarena/v2/deploy"
)

const (
	roleAssistant = "assistant"
	roleTool      = "tool"

	// The kinds of message row that are not something said.
	metaType           = "type"
	metaIsError        = "is_error"
	metaTypeToolCall   = "tool_call"
	metaTypeToolResult = "tool_result"
	metaTypeUsage      = "message_updated"

	callStatusPending = "pending"
	callStatusSuccess = "success"

	eventWorkflowTransitioned = "workflow.transitioned"
	artifactTypeFile          = "file"
)

// conversation is a session's transcript as PromptKit messages. ids holds the
// recorded id of each message, "" for one rebuilt from a tool call.
type conversation struct {
	messages    []types.Message
	ids         []string
	transitions []deploy.SessionTransition
}

// toolCall is a call and, once it ended, its outcome.
type toolCall struct {
	opened  *sessionToolCall
	outcome *sessionToolCall
}

// record is anything but a message that has a place in the transcript.
type record struct {
	after      int // how many recorded messages came before it
	seq        int64
	at         time.Time
	call       *toolCall
	transition *deploy.SessionTransition
}

// assembleConversation puts a session's records back in the order they
// happened. Omnia keeps what was said, the tool calls and the workflow's
// events apart, numbered in one sequence.
func assembleConversation(page *transcriptPage, events []sessionEvent) *conversation {
	said := slices.DeleteFunc(slices.Clone(page.Messages), func(m sessionMessage) bool {
		return m.Metadata[metaType] == metaTypeUsage
	})
	names := map[string]string{}
	answered := map[string]bool{}
	for i := range said {
		if said[i].Metadata[metaType] == metaTypeToolResult {
			answered[said[i].ToolCallID] = true
		}
	}
	records := append(callRecords(page.ToolCalls, said, names), transitionRecords(events, said)...)
	slices.SortStableFunc(records, func(a, b record) int {
		if a.after != b.after {
			return a.after - b.after
		}
		if a.seq != b.seq {
			return int(a.seq - b.seq)
		}
		return a.at.Compare(b.at)
	})

	conv := &conversation{messages: []types.Message{}}
	for i := 0; i <= len(said); i++ {
		n := 0
		for n < len(records) && records[n].after == i {
			n++
		}
		conv.addRecords(records[:n], answered)
		records = records[n:]
		if i < len(said) {
			conv.add(said[i].ID, saidMessage(&said[i], names))
		}
	}
	return conv
}

//nolint:gocritic // m is copied into the slice either way
func (c *conversation) add(id string, m types.Message) {
	c.messages = append(c.messages, m)
	c.ids = append(c.ids, id)
}

// addRecords adds what happened between two messages. The calls of one round
// are one assistant message, as the model made them, followed by their
// results. A result the transcript already holds is left to it.
func (c *conversation) addRecords(records []record, answered map[string]bool) {
	for len(records) > 0 {
		if t := records[0].transition; t != nil {
			t.MessageIndex = len(c.messages) - 1
			c.transitions = append(c.transitions, *t)
			records = records[1:]
			continue
		}
		n := 1
		for n < len(records) && records[n].call != nil && records[n].call.opened.Turn == records[0].call.opened.Turn {
			n++
		}
		c.addRound(records[:n], answered)
		records = records[n:]
	}
}

func (c *conversation) addRound(round []record, answered map[string]bool) {
	request := types.Message{Role: roleAssistant, Timestamp: round[0].at}
	for _, r := range round {
		request.ToolCalls = append(request.ToolCalls, types.MessageToolCall{
			ID: r.call.opened.CallID, Name: r.call.opened.Name, Args: callArguments(r.call.opened.Arguments),
		})
	}
	c.add("", request)
	for _, r := range round {
		if out := r.call.outcome; out != nil && !answered[out.CallID] {
			c.add("", types.Message{Role: roleTool, Timestamp: out.CreatedAt, ToolResult: callResult(out)})
		}
	}
}

// workflow is the recorded trace, nil when the session changed no state. The
// first state's prompt task is not recorded.
func (c *conversation) workflow() *deploy.SessionWorkflow {
	if len(c.transitions) == 0 {
		return nil
	}
	return &deploy.SessionWorkflow{EntryState: c.transitions[0].From, Transitions: c.transitions}
}

// callRecords groups a session's tool call rows by call and records each
// call's name in names.
func callRecords(rows []sessionToolCall, said []sessionMessage, names map[string]string) []record {
	calls := map[string]*toolCall{}
	var records []record
	for i := range rows {
		row := &rows[i]
		call, known := calls[row.CallID]
		if !known {
			call = &toolCall{opened: row}
			calls[row.CallID] = call
			names[row.CallID] = row.Name
			records = append(records, record{
				after: messagesBefore(said, row.SequenceNum, row.CreatedAt),
				seq:   row.SequenceNum, at: row.CreatedAt, call: call,
			})
		}
		if row.Status != callStatusPending {
			call.outcome = row
		}
	}
	return records
}

func transitionRecords(events []sessionEvent, said []sessionMessage) []record {
	var records []record
	for i := range events {
		e := &events[i]
		if e.EventType != eventWorkflowTransitioned {
			continue
		}
		var data struct {
			From       string `json:"from_state"`
			To         string `json:"to_state"`
			Event      string `json:"event"`
			PromptTask string `json:"prompt_task"`
		}
		if json.Unmarshal(e.Data, &data) != nil || data.To == "" {
			continue
		}
		records = append(records, record{
			after: messagesBefore(said, e.SequenceNum, e.Timestamp), seq: e.SequenceNum, at: e.Timestamp,
			transition: &deploy.SessionTransition{
				From: data.From, To: data.To, Event: data.Event, PromptTask: data.PromptTask,
			},
		})
	}
	return records
}

// messagesBefore counts the messages recorded before a record. One written
// before Omnia numbered records has sequence 0 and is placed by time.
func messagesBefore(said []sessionMessage, seq int64, at time.Time) int {
	n := 0
	for i := range said {
		earlier := said[i].SequenceNum < seq
		if seq == 0 {
			earlier = !said[i].Timestamp.After(at)
		}
		if earlier {
			n = i + 1
		}
	}
	return n
}

// saidMessage is one message row. Older records keep a tool call or its result
// as a message of its own.
func saidMessage(m *sessionMessage, names map[string]string) types.Message {
	switch m.Metadata[metaType] {
	case metaTypeToolCall:
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal([]byte(m.Content), &call) == nil && call.Name != "" {
			names[m.ToolCallID] = call.Name
			return types.Message{Role: roleAssistant, Timestamp: m.Timestamp, ToolCalls: []types.MessageToolCall{
				{ID: m.ToolCallID, Name: call.Name, Args: callArguments(call.Arguments)},
			}}
		}
	case metaTypeToolResult:
		result := &types.MessageToolResult{ID: m.ToolCallID, Name: names[m.ToolCallID]}
		if m.Metadata[metaIsError] == "true" {
			result.Error = m.Content
		} else {
			result.Parts = []types.ContentPart{types.NewTextPart(m.Content)}
		}
		return types.Message{Role: roleTool, Timestamp: m.Timestamp, ToolResult: result}
	}
	msg := types.Message{Role: m.Role, Content: m.Content, Timestamp: m.Timestamp}
	if len(m.Artifacts) > 0 {
		msg.Parts = artifactParts(m)
	}
	return msg
}

// artifactParts is a message's text and the files it carries. A file is named
// by its place in Omnia's media store; its bytes are not fetched.
func artifactParts(m *sessionMessage) []types.ContentPart {
	var parts []types.ContentPart
	if m.Content != "" {
		parts = append(parts, types.NewTextPart(m.Content))
	}
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		kind := a.Type
		if kind == artifactTypeFile {
			kind = types.ContentTypeDocument
		}
		parts = append(parts, types.ContentPart{Type: kind, Media: &types.MediaContent{
			StorageReference: &a.StorageURI, MIMEType: a.MIMEType, Filename: a.Filename,
		}})
	}
	return parts
}

func callArguments(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage("{}")
	}
	return raw
}

func callResult(row *sessionToolCall) *types.MessageToolResult {
	result := &types.MessageToolResult{ID: row.CallID, Name: row.Name, LatencyMs: row.DurationMs}
	if row.Status != callStatusSuccess {
		result.Error = row.ErrorMessage
		if result.Error == "" {
			result.Error = row.Status
		}
		return result
	}
	// A result is any JSON value. Most are a string, which holds the text the
	// model was given.
	var text string
	if json.Unmarshal(row.Result, &text) != nil {
		text = string(row.Result)
	}
	if text != "" {
		result.Parts = []types.ContentPart{types.NewTextPart(text)}
	}
	return result
}
