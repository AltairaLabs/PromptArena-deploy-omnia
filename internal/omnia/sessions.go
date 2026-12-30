package omnia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AltairaLabs/promptarena/v2/arena/generate"
	"github.com/AltairaLabs/promptarena/v2/deploy"
)

const (
	// maxSessionPage and maxSessionOffset are Omnia's own limits. It clamps a
	// larger offset without saying so, which would repeat the last page.
	maxSessionPage   = 100
	maxSessionOffset = 10000

	// protectedRunTag marks a session of an Arena run on a protected project,
	// whose transcript is a held-out test.
	protectedRunTag = "visibility:protected"

	cursorSeparator  = "/"
	resTypeSession   = "session"
	hintAdjustConfig = "check api_endpoint and workspace in the deploy config"
)

// Compile-time check that the Omnia provider implements the sessions capability.
var _ deploy.SessionSourceProvider = (*Provider)(nil)

// ListSessions returns one page of the workspace's recorded sessions.
//
// Verdict and eval type filters are applied by Omnia. Expectations are applied
// here, against each session's recorded evals, because a measurement outside
// an expected range is not a failure to Omnia.
func (p *Provider) ListSessions(
	ctx context.Context, req *deploy.ListSessionsRequest,
) (*deploy.ListSessionsResponse, error) {
	cfg, err := sessionConfig(req.DeployConfig)
	if err != nil {
		return nil, err
	}
	at, err := parseSessionCursor(req.Cursor)
	if err != nil {
		return nil, err
	}
	client := httpClientFor(cfg)
	page, err := client.listSessions(ctx, sessionQuery(req, at))
	if err != nil {
		return nil, sessionsError("list", "sessions of workspace", cfg.Workspace, err)
	}

	resp := &deploy.ListSessionsResponse{Sessions: []deploy.SessionSummary{}}
	for i := range page.Sessions {
		row := &page.Sessions[i]
		violated, vErr := violatesExpectations(ctx, client, row, req.Expectations)
		if vErr != nil {
			return nil, sessionsError("read evals of", resTypeSession, row.ID, vErr)
		}
		if len(req.Expectations) > 0 && !violated {
			continue
		}
		summary := sessionSummary(row)
		summary.HasFailures = summary.HasFailures || violated
		resp.Sessions = append(resp.Sessions, summary)
	}
	if page.HasMore && len(page.Sessions) > 0 {
		if resp.NextCursor, err = at.next(page.Sessions); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// GetSession returns one session in full, once it is shown to be one that may
// be copied into a scenario. That is decided before its transcript is read.
func (p *Provider) GetSession(
	ctx context.Context, req *deploy.GetSessionRequest,
) (*deploy.GetSessionResponse, error) {
	cfg, err := sessionConfig(req.DeployConfig)
	if err != nil {
		return nil, err
	}
	client := httpClientFor(cfg)
	fail := func(err error) (*deploy.GetSessionResponse, error) {
		return nil, sessionsError("get", resTypeSession, req.SessionID, err)
	}

	row, err := client.getSession(ctx, req.SessionID)
	if err != nil {
		return fail(err)
	}
	if refused := admitSession(ctx, client, req.SessionID, row); refused != nil {
		return nil, refused
	}
	transcript, err := client.sessionTranscript(ctx, req.SessionID)
	if err != nil {
		return fail(err)
	}
	events, err := client.sessionEvents(ctx, req.SessionID)
	if err != nil {
		return fail(err)
	}
	rows, err := client.sessionEvals(ctx, req.SessionID)
	if err != nil {
		return fail(err)
	}

	conv := assembleConversation(transcript, events)
	messages, err := json.Marshal(conv.messages)
	if err != nil {
		return fail(err)
	}
	evals := generate.EvalResultsFromRows(evalRows(rows), generate.UserTurnIndex(conv.messages, conv.ids))
	detail := deploy.SessionDetail{
		SessionSummary: sessionSummary(row),
		Messages:       messages,
		Pack:           sessionPack(row),
		Workflow:       conv.workflow(),
		Evals:          wireEvals(evals),
	}
	detail.TurnCount = len(conv.messages)
	detail.HasFailures = generate.HasFailedVerdict(evals)
	return &deploy.GetSessionResponse{Session: detail}, nil
}

// admitSession refuses a session whose words may not be copied into a
// scenario.
//
// Omnia holds its own "save as scenario" to the choice of the person the
// session belongs to, and records the copy so that erasing the person's data
// finds it. It offers an outside caller neither. So a person's session is
// served only from a workspace that enforces no privacy choices, where Omnia
// checks nothing either; when that cannot be shown, the answer is no.
func admitSession(ctx context.Context, client *httpClient, id string, row *sessionRow) error {
	if slices.Contains(row.Tags, protectedRunTag) {
		return fmt.Errorf("session %q is of a run on a protected project, so it cannot be turned into a scenario", id)
	}
	if row.VirtualUserID != nil && *row.VirtualUserID == "" {
		return nil
	}
	free, err := client.privacyNeverAskedFor(ctx)
	if free {
		return nil
	}
	reason := "this workspace enforces privacy choices, and Omnia does not tell the adapter what this person chose"
	if err != nil {
		reason = "the workspace's privacy settings could not be read: " + sessionErrorMessage(err)
	}
	return fmt.Errorf("session %q belongs to a person and was not copied: %s. "+
		"Save it as a scenario in Omnia, which checks their choice first", id, reason)
}

// sessionConfig parses the deploy config and checks the three fields reading
// sessions needs. The rest of the config describes a deployment.
func sessionConfig(raw string) (*Config, error) {
	cfg, err := parseConfig(raw)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, f := range []struct{ name, value string }{
		{"api_endpoint", cfg.APIEndpoint}, {"workspace", cfg.Workspace}, {"api_token", cfg.resolveToken()},
	} {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("omnia: reading sessions needs %s in the deploy config "+
			"(run \"promptarena deploy login\")", strings.Join(missing, ", "))
	}
	if !workspaceNamePattern.MatchString(cfg.Workspace) {
		return nil, fmt.Errorf("omnia: workspace %q is not a valid name", cfg.Workspace)
	}
	return cfg, nil
}

// sessionCursor is a position in a listing, newest first. before pins the
// listing to the sessions that existed at its first page, so one recorded
// meanwhile does not shift the rest and repeat a session.
type sessionCursor struct {
	offset int
	before time.Time
}

func parseSessionCursor(raw string) (sessionCursor, error) {
	if raw == "" {
		return sessionCursor{}, nil
	}
	offset, before, _ := strings.Cut(raw, cursorSeparator)
	n, nErr := strconv.Atoi(offset)
	t, tErr := time.Parse(time.RFC3339Nano, before)
	if nErr != nil || tErr != nil || n < 0 {
		return sessionCursor{}, fmt.Errorf("omnia: %q is not a session cursor of this adapter", raw)
	}
	return sessionCursor{offset: n, before: t}, nil
}

// next is the cursor of the page after rows.
func (c sessionCursor) next(rows []sessionRow) (string, error) {
	offset := c.offset + len(rows)
	if offset > maxSessionOffset {
		return "", fmt.Errorf("omnia: more than %d sessions match, and Omnia lists no further: "+
			"narrow the listing with --filter-passed or --filter-eval-type", maxSessionOffset)
	}
	before := c.before
	if before.IsZero() {
		// The bound is exclusive, and Omnia keeps time to the microsecond.
		before = rows[0].CreatedAt.Add(time.Microsecond)
	}
	return strconv.Itoa(offset) + cursorSeparator + before.UTC().Format(time.RFC3339Nano), nil
}

func sessionQuery(req *deploy.ListSessionsRequest, at sessionCursor) url.Values {
	limit := maxSessionPage
	if req.Limit > 0 {
		limit = min(req.Limit, maxSessionPage)
	}
	q := url.Values{paramLimit: {strconv.Itoa(limit)}}
	if at.offset > 0 {
		q.Set("offset", strconv.Itoa(at.offset))
		q.Set("to", at.before.Format(time.RFC3339Nano))
	}
	if req.FilterEvalType != "" {
		q.Set("evalType", req.FilterEvalType)
	}
	// "Failed" includes a violated expectation, which Omnia knows nothing of:
	// asking it for failed verdicts would hide those sessions.
	if req.FilterPassed != nil && (*req.FilterPassed || len(req.Expectations) == 0) {
		q.Set("passed", strconv.FormatBool(*req.FilterPassed))
	}
	return q
}

// violatesExpectations reports whether the session measured outside one of
// the ranges, or never measured it. A session Omnia counts no evals for is
// decided without asking for them.
func violatesExpectations(
	ctx context.Context, client *httpClient, row *sessionRow, wire []deploy.SessionExpectation,
) (bool, error) {
	if len(wire) == 0 {
		return false, nil
	}
	var rows []sessionEvalRow
	if row.EvalSummary == nil || row.EvalSummary.Total > 0 {
		var err error
		if rows, err = client.sessionEvals(ctx, row.ID); err != nil {
			return false, err
		}
	}
	expectations := make([]generate.Expectation, len(wire))
	for i, e := range wire {
		expectations[i] = generate.Expectation{EvalID: e.EvalID, Min: e.Min, Max: e.Max}
	}
	return generate.ViolatesAny(generate.EvalResultsFromRows(evalRows(rows), nil), expectations), nil
}

func sessionSummary(row *sessionRow) deploy.SessionSummary {
	return deploy.SessionSummary{
		ID:          row.ID,
		ScenarioID:  row.ArenaScenario,
		ProviderID:  row.AgentName,
		Timestamp:   row.CreatedAt,
		TurnCount:   row.MessageCount,
		HasFailures: row.EvalSummary != nil && row.EvalSummary.Failed > 0,
		Tags:        row.Tags,
	}
}

func sessionPack(row *sessionRow) *deploy.SessionPack {
	pack := deploy.SessionPack{
		Name: row.PromptPackName, Version: row.PromptPackVersion, Digest: row.PromptPackDigest,
	}
	if pack == (deploy.SessionPack{}) {
		return nil
	}
	return &pack
}

func evalRows(rows []sessionEvalRow) []generate.EvalRow {
	out := make([]generate.EvalRow, len(rows))
	for i := range rows {
		r := &rows[i]
		out[i] = generate.EvalRow{
			ID: r.EvalID, Type: r.EvalType, Kind: r.Kind, Score: r.Score, Passed: r.Passed, MessageID: r.MessageID,
		}
		// Details of another shape have no place in a scenario.
		_ = json.Unmarshal(r.Details, &out[i].Details)
	}
	return out
}

func wireEvals(evals []generate.EvalResult) []deploy.SessionEval {
	out := make([]deploy.SessionEval, len(evals))
	for i := range evals {
		e := &evals[i]
		out[i] = deploy.SessionEval{
			ID: e.ID, Type: e.Type, Kind: e.Kind, Score: e.Score, Passed: e.Passed, Details: e.Details, Turn: e.Turn,
		}
	}
	return out
}

// sessionsError explains a failed read: what was asked, what Omnia said, and
// what to do about it.
func sessionsError(operation, resType, name string, err error) error {
	category, hint := classifyCause(err)
	var he *HTTPError
	switch {
	case errors.Is(err, errNotJSON):
		category, hint = ErrCategoryConfiguration, "check that api_endpoint is Omnia's address"
	case !errors.As(err, &he):
	case he.StatusCode == httpStatusUnauthorized:
		hint = "the token was not accepted; run \"promptarena deploy login\" or set OMNIA_API_TOKEN"
	case he.StatusCode == httpStatusForbidden:
		hint = "the token's owner needs permission to read this workspace's sessions"
	case he.StatusCode == httpStatusNotFound:
		hint = hintAdjustConfig
	}
	return &DeployError{
		Category: category, ResourceType: resType, ResourceName: name, Operation: operation,
		Message: sessionErrorMessage(err), Remediation: hint,
	}
}

// sessionErrorMessage is Omnia's own words where it sent any, without the
// empty result fields its error bodies carry.
func sessionErrorMessage(err error) string {
	var he *HTTPError
	if !errors.As(err, &he) {
		return err.Error()
	}
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
		Details string `json:"details"`
	}
	_ = json.Unmarshal([]byte(he.Body), &body)
	parts := []string{fmt.Sprintf("HTTP %d", he.StatusCode)}
	for _, s := range []string{body.Error, body.Message, body.Detail, body.Details} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ": ")
}
