package frontdoor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// descriptionWordBound is the measured total of the tool descriptions.
// Each description is at most 30 words.
const descriptionWordBound = 222

// parentContinuationMax is the longest continuation parentCursorOK accepts.
const parentContinuationMax = 4096

// noStandingAuthority is the whole success result when no authority file is installed.
const noStandingAuthority = "No standing authority is installed for this caller. Ask the owner once, and record the answer on the work item."

// authorityMaxBytes is the largest authority file standing_authority will return.
const authorityMaxBytes = 4096

// tool descriptions stay at or under 30 words. Their total is descriptionWordBound.
var frontDoorTools = []map[string]any{
	// Read-only tracker search: a repeat writes nothing, deletes nothing, and does not leave the project.
	tool("backlog_find", "Find work items by text, status, or parent epic. Read only.", hints(true, false, true, false), map[string]any{
		"text":   map[string]any{"type": "string"},
		"status": map[string]any{"type": "string"},
		"epic":   map[string]any{"type": "integer", "minimum": 1},
	}, nil),
	// Read-only item read: a repeat writes nothing, deletes nothing, and does not leave the project.
	tool("backlog_show", "Read one work item, including scope, acceptance, and constraints.", hints(true, false, true, false), map[string]any{
		"id": map[string]any{"type": "integer", "minimum": 1},
	}, []string{"id"}),
	// Creates a kept item. A repeat with the same epic and title reuses that source key and writes nothing when the text still matches.
	tool("backlog_create", "Create a story under an epic. Search first. The write is attributed to meatball, not Tom.", hints(false, false, true, false), map[string]any{
		"epic":       map[string]any{"type": "integer", "minimum": 1},
		"title":      map[string]any{"type": "string"},
		"scope":      map[string]any{"type": "string"},
		"acceptance": map[string]any{"type": "string"},
	}, []string{"epic", "title", "scope"}),
	// Sets field text. opwork groom patches and adds a journal note on every call, so a repeat is not the same state. Nothing is deleted.
	tool("backlog_groom", "Replace an item's scope, acceptance, or constraints, then read the item back.", hints(false, false, false, false), map[string]any{
		"id": map[string]any{"type": "integer", "minimum": 1},
		"fields": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
			"description": map[string]any{"type": "string"},
			"acceptance":  map[string]any{"type": "string"},
			"constraints": map[string]any{"type": "string"},
		}},
	}, []string{"id", "fields"}),
	// Sets priority. opwork order writes nothing when that priority already matches. Nothing is deleted.
	tool("backlog_order", "Set an item's priority, which decides what goes next, then read it back.", hints(false, false, true, false), map[string]any{
		"id":       map[string]any{"type": "integer", "minimum": 1},
		"priority": map[string]any{"type": "string"},
	}, []string{"id", "priority"}),
	// Closes an item and keeps it. opwork complete posts another evidence comment when Accepted is not yet allowed, so a repeat is not the same state.
	tool("backlog_close", "Close with evidence; caller's coordinator takeover requires reclaimed pod and stopped workers. Holds stay held; retry reclaim refusals later.", hints(false, false, false, false), map[string]any{
		"id":       map[string]any{"type": "integer", "minimum": 1},
		"evidence": map[string]any{"type": "string"},
	}, []string{"id", "evidence"}),
	// Starts an agent that can reach the web. A repeat returns the retained session for coordinator-<item> and does not post another create while that record exists.
	tool("coordinator_start", "Start one coordinator for an item. Model is required and is the full id Tom named. No effort. Optional title is role text set at create.", hints(false, false, true, true), map[string]any{
		"item":    map[string]any{"type": "integer", "minimum": 1},
		"repo":    map[string]any{"type": "string"},
		"project": map[string]any{"type": "string"},
		"model":   map[string]any{"type": "string"},
		"title":   map[string]any{"type": "string"},
		"hours":   map[string]any{"type": "integer", "minimum": 1, "maximum": 4},
		"workers": map[string]any{"type": "integer", "minimum": 1, "maximum": 4},
	}, []string{"item", "model", "hours", "workers"}),
	// Read-only session read: a repeat writes nothing, deletes nothing, and talks only to the operator.
	tool("session_status", "Read one session this caller started, by name or item, including any retained outcome.", hints(true, false, true, false), map[string]any{
		"name": map[string]any{"type": "string"},
		"item": map[string]any{"type": "integer", "minimum": 1},
	}, nil),
	// Reaps a session. Clean-up then removes the task and keeps only rescued unpushed work. A second reap during that delete changes nothing.
	tool("session_stop", "Stop one session this caller started. A refusal from the operator is reported plainly.", hints(false, true, true, false), map[string]any{
		"name": map[string]any{"type": "string"},
	}, []string{"name"}),
	// Read-only list of Asks and held items: a repeat writes nothing, deletes nothing, and does not leave those systems.
	tool("waiting_on_tom", "List open Asks for this caller's sessions and items that need Tom's approval or answer.", hints(true, false, true, false), map[string]any{}, nil),
	// Read-only read of the configured authority file: a repeat writes nothing, deletes nothing, and reads no other path.
	tool("standing_authority", "Read the owner's standing instruction installed for this caller.", hints(true, false, true, false), map[string]any{}, nil),
	// Read-only list of notes addressed to this caller. Names, kinds and ages only: a repeat writes nothing and returns no text.
	tool("parent_waiting", "List notes waiting from sessions this caller started. Names, kinds and ages only.", hints(true, false, true, false), map[string]any{
		"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
		"continue": map[string]any{"type": "string", "maxLength": parentContinuationMax},
	}, nil),
	// Read-only read of one note, including its stored text. A repeat writes nothing.
	tool("parent_read", "Read one note to this caller, including its text, from a session this caller started.", hints(true, false, true, false), map[string]any{
		"name": map[string]any{"type": "string"},
	}, []string{"name"}),
	// Stores one answer. The same key and text confirm the stored answer. A different answer is refused. Nothing is deleted.
	tool("parent_answer", "Store one answer to a note from a session this caller started. A second different answer is refused.", hints(false, false, true, false), map[string]any{
		"name": map[string]any{"type": "string"},
		"key":  map[string]any{"type": "string"},
		"text": map[string]any{"type": "string"},
	}, []string{"name", "key", "text"}),
	// Stores one plain message. The same key and text confirm it. Nothing is deleted.
	tool("parent_send", "Send one message to a session this caller started. The session reads it with its next parent read.", hints(false, false, true, false), map[string]any{
		"session": map[string]any{"type": "string"},
		"key":     map[string]any{"type": "string"},
		"text":    map[string]any{"type": "string"},
	}, []string{"session", "key", "text"}),
}

// hints fills Tool.annotations. The four fields are ToolAnnotations in the MCP
// schema for protocol 2025-03-26 and for 2025-11-25. The names and the nesting
// under annotations are the same in both, and this server follows that object.
func hints(readOnly, destructive, idempotent, openWorld bool) map[string]any {
	return map[string]any{
		"readOnlyHint":    readOnly,
		"destructiveHint": destructive,
		"idempotentHint":  idempotent,
		"openWorldHint":   openWorld,
	}
}

func tool(name, description string, annotations, properties map[string]any, required []string) map[string]any {
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
	if required != nil {
		schema["required"] = required
	}
	return map[string]any{"name": name, "description": description, "inputSchema": schema, "annotations": annotations}
}

func (h *handler) callTool(ctx context.Context, name string, raw json.RawMessage, redact func(string) string) (string, error) {
	args, err := decodeArgs(raw, h.oauth != nil)
	if err != nil {
		return "", err
	}
	if a := requestAudit(ctx); a != nil {
		for _, key := range []string{"id", "item", "epic"} {
			if id, ok, _ := intArg(args, key); ok {
				a.Item = id
				break
			}
		}
	}
	switch name {
	case "backlog_find":
		return h.backlogFind(ctx, args)
	case "backlog_show":
		return h.backlogShow(ctx, args, redact)
	case "backlog_comment":
		return h.backlogComment(ctx, args)
	case "backlog_create":
		return h.backlogCreate(ctx, args)
	case "backlog_groom":
		return h.backlogGroom(ctx, args)
	case "backlog_order":
		return h.backlogOrder(ctx, args)
	case "backlog_status":
		return h.backlogStatus(ctx, args)
	case "backlog_close":
		return h.backlogClose(ctx, args)
	case "coordinator_start":
		return h.coordinatorStart(ctx, args)
	case "session_status":
		return h.sessionStatus(ctx, args)
	case "session_list":
		return h.sessionList(ctx, args)
	case "session_stop":
		return h.sessionStop(ctx, args)
	case "waiting_on_tom":
		return h.waitingOnTom(ctx, args)
	case "standing_authority":
		return h.standingAuthority(args)
	case "parent_waiting":
		return h.parentWaiting(ctx, args)
	case "parent_read":
		return h.parentRead(ctx, args)
	case "parent_answer":
		return h.parentAnswer(ctx, args)
	case "parent_send":
		return h.parentSend(ctx, args)
	default:
		return "", fmt.Errorf("unknown tool %s", name)
	}
}

func (h *handler) backlogFind(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args, "text", "status", "epic"); err != nil {
		return "", err
	}
	text, _, err := strArg(args, "text")
	if err != nil {
		return "", err
	}
	status, _, err := strArg(args, "status")
	if err != nil {
		return "", err
	}
	epic, _, err := intArg(args, "epic")
	if err != nil {
		return "", err
	}
	argv := []string{"search"}
	if status != "" {
		argv = append(argv, opt("status", status))
	}
	if epic > 0 {
		argv = append(argv, opt("parent", strconv.FormatInt(epic, 10)))
	}
	if strings.TrimSpace(text) != "" {
		argv = append(argv, "--", text)
	}
	return h.work.call(ctx, argv...)
}

func (h *handler) backlogShow(ctx context.Context, args map[string]any, redact func(string) string) (string, error) {
	keys := []string{"id"}
	if h.oauth != nil {
		keys = append(keys, "comment")
	}
	if err := only(args, keys...); err != nil {
		return "", err
	}
	id, ok, err := intArg(args, "id")
	if err != nil || !ok {
		return "", need(err, "id")
	}
	argv := []string{"show", strconv.FormatInt(id, 10)}
	if h.oauth == nil {
		return h.work.call(ctx, argv...)
	}
	comment, hasComment, err := intArg(args, "comment")
	if err != nil || hasComment && (comment <= 0 || comment > workItemMaximum) {
		return "", errors.New("comment must be a positive whole comment number")
	}
	return h.duetShowBoard(ctx, argv, comment, redact)
}

func (h *handler) backlogCreate(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args, "epic", "title", "scope", "acceptance"); err != nil {
		return "", err
	}
	epic, ok, err := intArg(args, "epic")
	if err != nil || !ok {
		return "", need(err, "epic")
	}
	title, ok, err := strArg(args, "title")
	if err != nil || !ok || strings.TrimSpace(title) == "" {
		return "", need(err, "title")
	}
	scope, ok, err := strArg(args, "scope")
	if err != nil || !ok || strings.TrimSpace(scope) == "" {
		return "", need(err, "scope")
	}
	acceptance, _, err := strArg(args, "acceptance")
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(title, "\r\n") || len(title) > 255 || len(scope) > maxField || len(acceptance) > maxField {
		return "", errors.New("title, scope or acceptance is empty, too long, or title spans lines")
	}
	if err := h.admitDuetWrite(ctx); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(epic, 10) + "\n" + title))
	prefix := h.callerSettings().sourcePrefix
	argv := []string{"create", opt("epic", strconv.FormatInt(epic, 10)), opt("subject", title), opt("source-key", fmt.Sprintf("%s-%d-%x", prefix, epic, sum[:8])), opt("description", scope)}
	if strings.TrimSpace(acceptance) != "" {
		argv = append(argv, opt("acceptance", acceptance))
	}
	return h.work.call(ctx, argv...)
}

func (h *handler) backlogGroom(ctx context.Context, args map[string]any) (string, error) {
	keys := []string{"id", "fields"}
	if h.oauth != nil {
		keys = append(keys, "lock")
	}
	if err := only(args, keys...); err != nil {
		return "", err
	}
	id, ok, err := intArg(args, "id")
	if err != nil || !ok {
		return "", need(err, "id")
	}
	fields, ok, err := objectArg(args, "fields")
	if err != nil || !ok {
		return "", need(err, "fields")
	}
	if err := only(fields, "description", "acceptance", "constraints"); err != nil {
		return "", err
	}
	root := ""
	var lock *int64
	if h.oauth != nil {
		root = os.Getenv("XDG_RUNTIME_DIR")
		if arg, present := args["lock"]; present {
			n, ok := arg.(json.Number)
			value, parseErr := n.Int64()
			if !ok || parseErr != nil || value < 0 || value > duetLockMaximum {
				return "", errors.New("lock must be a nonnegative whole number from backlog_show")
			}
			lock = &value
		}
	}
	var item duetItem
	dir, err := os.MkdirTemp(root, "frontdoor-")
	if err != nil {
		return "", errors.New("could not store the groom text")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	argv := []string{"groom", strconv.FormatInt(id, 10)}
	wrote := 0
	for _, name := range []string{"description", "acceptance", "constraints"} {
		text, present, err := strArg(fields, name)
		if err != nil {
			return "", err
		}
		if !present {
			continue
		}
		if h.oauth != nil && (strings.Contains(text, "[redacted]") || strings.Contains(text, "[truncated]")) {
			return "", fmt.Errorf("%s contains [redacted] or [truncated]. Groom replaces the whole field and would save the placeholder as text", name)
		}
		if strings.TrimSpace(text) == "" || len(text) > maxField {
			return "", fmt.Errorf("%s is empty or too long", name)
		}
		path, err := writeField(dir, name, text)
		if err != nil {
			return "", errors.New("could not store the groom text")
		}
		argv = append(argv, opt(name, path))
		wrote++
	}
	if wrote == 0 {
		return "", errors.New("groom needs description, acceptance, or constraints")
	}
	if h.oauth != nil {
		if err := h.admitDuetWrite(ctx); err != nil {
			return "", err
		}
		item, err = h.readDuetItem(ctx, id, false)
		if err != nil {
			return "", err
		}
		if lock != nil && *item.Lock != *lock {
			return "", errors.New("the item changed since backlog_show. Please read it again before grooming")
		}
		argv = append(argv, item.lockArg())
	}
	text, err := h.work.call(ctx, argv...)
	if h.oauth != nil && err != nil && strings.HasPrefix(text, "CONFLICT:") {
		return "", errors.New("the item changed since backlog_show. Please read it again before grooming")
	}
	if h.oauth != nil && item.Owner != nil {
		text += duetOwnerLine(*item.Owner)
	}
	return text, err
}

func duetOwnerLine(owner string) string {
	if owner == "" {
		return "\nowner: unclaimed"
	}
	return fmt.Sprintf("\nowner: %q", owner)
}

func (h *handler) backlogOrder(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args, "id", "priority"); err != nil {
		return "", err
	}
	id, ok, err := intArg(args, "id")
	if err != nil || !ok {
		return "", need(err, "id")
	}
	priority, ok, err := strArg(args, "priority")
	if err != nil || !ok || strings.TrimSpace(priority) == "" {
		return "", need(err, "priority")
	}
	argv := []string{"order", strconv.FormatInt(id, 10), opt("priority", priority)}
	if h.oauth != nil {
		if err := checkDuetComment(priority); err != nil {
			return "", err
		}
		if err := h.admitDuetWrite(ctx); err != nil {
			return "", err
		}
		item, err := h.readDuetItem(ctx, id, false)
		if err != nil {
			return "", err
		}
		if strings.EqualFold(priority, item.Priority) {
			return "priority: " + item.Priority + duetOwnerLine(*item.Owner), nil
		}
		text, err := h.work.call(ctx, append(argv, item.lockArg())...)
		return text + duetOwnerLine(*item.Owner), err
	}
	return h.work.call(ctx, argv...)
}

func (h *handler) backlogClose(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args, "id", "evidence"); err != nil {
		return "", err
	}
	id, ok, err := intArg(args, "id")
	if err != nil || !ok {
		return "", need(err, "id")
	}
	evidence, ok, err := strArg(args, "evidence")
	if err != nil || !ok || strings.TrimSpace(evidence) == "" {
		return "", need(err, "evidence")
	}
	if len(evidence) > maxField {
		return "", errors.New("evidence is too long")
	}
	if h.oauth != nil {
		if err := checkDuetComment(evidence); err != nil {
			return "", err
		}
		if err := h.admitDuetWrite(ctx); err != nil {
			return "", err
		}
	}
	return h.closeCoordinatorItem(ctx, id, evidence)
}

func (h *handler) coordinatorStart(ctx context.Context, args map[string]any) (string, error) {
	if _, ok := args["effort"]; ok {
		return "", errors.New("effort is not a setting; the model uses its preset")
	}
	if err := only(args, "item", "repo", "project", "model", "title", "hours", "workers"); err != nil {
		return "", err
	}
	item, ok, err := intArg(args, "item")
	if err != nil || !ok {
		return "", need(err, "item")
	}
	repo, _, err := strArg(args, "repo")
	if err != nil {
		return "", err
	}
	project, _, err := strArg(args, "project")
	if err != nil {
		return "", err
	}
	model, _, err := strArg(args, "model")
	if err != nil {
		return "", err
	}
	title, _, err := strArg(args, "title")
	if err != nil {
		return "", err
	}
	hours, hoursOK, err := intArg(args, "hours")
	if err != nil || !hoursOK {
		return "", need(err, "hours")
	}
	workers, workersOK, err := intArg(args, "workers")
	if err != nil || !workersOK {
		return "", need(err, "workers")
	}
	// PrepareCoordinatorStart refuses a missing model before Execute talks to the operator.
	in := agentrun.CoordinatorStartInput{Item: item, Repo: repo, Project: project, Model: strings.TrimSpace(model), Title: strings.TrimSpace(title), Hours: int(hours), Workers: int(workers)}
	if h.oauth != nil {
		return h.duetCoordinatorStart(ctx, in)
	}
	out, err := agentrun.ExecuteCoordinatorStart(ctx, h.op, in)
	if err != nil {
		return "", plainRefusal(err)
	}
	return formatSession(out), nil
}

func (h *handler) sessionStatus(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args, "name", "item"); err != nil {
		return "", err
	}
	name, hasName, err := strArg(args, "name")
	if err != nil {
		return "", err
	}
	item, hasItem, err := intArg(args, "item")
	if err != nil {
		return "", err
	}
	if hasName == hasItem {
		return "", errors.New("session_status takes a session name or an item, not both and not neither")
	}
	in := agentrun.CoordinatorStatusInput{Name: name}
	if hasItem {
		in.Item = item
	}
	if h.oauth != nil {
		return h.duetSessionStatus(ctx, in)
	}
	out, err := agentrun.ExecuteCoordinatorStatus(ctx, h.op, in)
	if err != nil {
		return "", plainRefusal(err)
	}
	var line string
	if n, complete, err := h.countWaiting(ctx, out.Session.Name, out.Session.UID); err != nil {
		line = "parent notes waiting: unavailable\n"
	} else if !complete {
		line = "parent notes waiting: incomplete\n"
	} else {
		line = fmt.Sprintf("parent notes waiting: %d\n", n)
	}
	return formatSession(out) + line, nil
}

func (h *handler) countWaiting(ctx context.Context, session, uid string) (int, bool, error) {
	if session == "" || uid == "" {
		return 0, false, nil
	}
	n := 0
	cursor := ""
	for page := 0; page < 42; page++ {
		list, err := h.op.ListParentNotes(ctx, apiv1.ParentNotesInbox, 100, cursor, true)
		if err != nil {
			return 0, false, err
		}
		for _, item := range list.Items {
			if item.Sender.Name == session && item.Sender.UID == uid {
				n++
			}
		}
		if list.Continue == "" {
			return n, true, nil
		}
		if !parentCursorOK(list.Continue) {
			return 0, false, nil
		}
		cursor = list.Continue
	}
	return 0, false, nil
}

func (h *handler) sessionStop(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args, "name"); err != nil {
		return "", err
	}
	name, ok, err := strArg(args, "name")
	if err != nil || !ok || strings.TrimSpace(name) == "" {
		return "", need(err, "name")
	}
	if h.oauth != nil {
		return h.duetSessionStop(ctx, name)
	}
	sess, err := agentrun.ExecuteCoordinatorStop(ctx, h.op, name)
	if err != nil {
		return "", plainRefusal(err)
	}
	text := fmt.Sprintf("name: %s\nstate: %s\n", sess.Name, sess.Phase)
	if sess.Reaping {
		text += "reaping: true\n"
	}
	return text, nil
}

func (h *handler) standingAuthority(args map[string]any) (string, error) {
	if err := only(args); err != nil {
		return "", err
	}
	return readStandingAuthority(h.authorityFile)
}

// readStandingAuthority reads the file named by the process flag. The path is
// never taken from the tool call. A larger file is refused whole, not truncated.
func readStandingAuthority(path string) (string, error) {
	if path == "" {
		return noStandingAuthority, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return noStandingAuthority, nil
		}
		return "", errors.New("the standing authority file cannot be read")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("the standing authority file cannot be read")
	}
	if info.Size() > authorityMaxBytes {
		return "", errors.New("the standing authority file is larger than 4096 bytes")
	}
	b, err := io.ReadAll(io.LimitReader(f, authorityMaxBytes+1))
	if err != nil {
		return "", errors.New("the standing authority file cannot be read")
	}
	if len(b) > authorityMaxBytes {
		return "", errors.New("the standing authority file is larger than 4096 bytes")
	}
	if len(b) == 0 {
		return noStandingAuthority, nil
	}
	if !utf8.Valid(b) {
		return "", errors.New("the standing authority file is not UTF-8 text")
	}
	for _, r := range string(b) {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return "", errors.New("the standing authority file contains a control character")
		}
	}
	return string(b), nil
}

func (h *handler) waitingOnTom(ctx context.Context, args map[string]any) (string, error) {
	if err := only(args); err != nil {
		return "", err
	}
	var b strings.Builder
	asks, err := h.op.ListAsks(ctx)
	if h.oauth != nil {
		askErr := err
		if duetOperatorDenied(askErr) {
			b.WriteString("The operator has no route that lists open Asks for sessions this caller started.\n")
			askErr = nil
		} else if askErr != nil {
			b.WriteString("Could not list operator Asks.\n")
		} else {
			b.WriteString(formatAsks(asks))
		}
		text, trackerErr := h.work.call(ctx, "search", "--status=Needs approval,Needs answer")
		if trackerErr != nil {
			b.WriteString("Could not list held tracker items.\n")
		}
		b.WriteString(text)
		return b.String(), errors.Join(askErr, trackerErr)
	}
	switch {
	case err == nil:
		b.WriteString(formatAsks(asks))
	case agentrun.OperatorRefused(err):
		b.WriteString("The operator has no route that lists open Asks for sessions this caller started.\n")
	default:
		fmt.Fprintf(&b, "The operator did not list Asks: %s\n", err.Error())
	}
	text, err := h.work.call(ctx, "search", "--status=Needs approval,Needs answer")
	if text != "" {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	if err != nil {
		return b.String(), err
	}
	return b.String(), nil
}

func plainRefusal(err error) error {
	if agentrun.OperatorRefused(err) {
		return fmt.Errorf("refused: %s", err.Error())
	}
	return err
}

func formatSession(out agentrun.CoordinatorOutcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "name: %s\nstate: %s\n", out.Session.Name, out.Session.Phase)
	if out.Item > 0 {
		fmt.Fprintf(&b, "item: https://work.haynesnetwork.com/projects/haynes-engineering/work_packages/%d\n", out.Item)
	}
	if out.Session.Reaping {
		b.WriteString("reaping: true\n")
	}
	if v := out.Session.TaskVerdict(); v != nil {
		fmt.Fprintf(&b, "task: %s (%s): %s\n", v.State, v.Reason, v.Message)
	}
	if o := out.Session.TaskOutcome; o != nil && o.Validate() == nil {
		fmt.Fprintf(&b, "summary: %s\n", o.Record.Summary)
		for _, pr := range o.Record.PRURLs {
			fmt.Fprintf(&b, "PR: %s\n", pr)
		}
		for _, head := range o.Record.HeadSHAs {
			fmt.Fprintf(&b, "head: %s\n", head)
		}
	}
	return b.String()
}

func formatAsks(list apiv1.AskList) string {
	var b strings.Builder
	n := 0
	for _, ask := range list.Asks {
		if ask.State != apiv1.AskStateOpen {
			continue
		}
		n++
		question := strings.Join(strings.Fields(ask.Question), " ")
		if len(question) > 240 {
			question = question[:240] + "..."
		}
		fmt.Fprintf(&b, "ask %s session %s item %d: %s\n", ask.ID, ask.Context.SessionName, ask.Context.WorkPackage, question)
	}
	if n == 0 {
		b.WriteString("open asks: none\n")
	}
	if !list.Complete {
		b.WriteString("More asks may exist beyond this page.\n")
	}
	return b.String()
}

const maxField = 100_000

func opt(name, value string) string { return "--" + name + "=" + value }

func need(err error, name string) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("%s is required", name)
}

func decodeArgs(raw json.RawMessage, exactNumbers bool) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, nil
	}
	var args map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if exactNumbers {
		decoder.UseNumber()
	}
	if err := decoder.Decode(&args); err != nil {
		return nil, errors.New("arguments must be an object")
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

func only(args map[string]any, keys ...string) error {
	if unknownArgument(args, keys...) {
		return fmt.Errorf("unknown argument %s", unknownArgumentName(args, keys...))
	}
	return nil
}

func onlyFixed(args map[string]any, keys ...string) error {
	if unknownArgument(args, keys...) {
		return errors.New("unknown argument")
	}
	return nil
}

func unknownArgument(args map[string]any, keys ...string) bool {
	allow := make(map[string]bool, len(keys))
	for _, key := range keys {
		allow[key] = true
	}
	for key := range args {
		if !allow[key] {
			return true
		}
	}
	return false
}

func unknownArgumentName(args map[string]any, keys ...string) string {
	allow := make(map[string]bool, len(keys))
	for _, key := range keys {
		allow[key] = true
	}
	for key := range args {
		if !allow[key] {
			return key
		}
	}
	return ""
}

func strArg(args map[string]any, key string) (string, bool, error) {
	value, ok := args[key]
	if !ok || value == nil {
		return "", false, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", true, fmt.Errorf("%s must be a string", key)
	}
	return text, true, nil
}

func intArg(args map[string]any, key string) (int64, bool, error) {
	value, ok := args[key]
	if !ok || value == nil {
		return 0, false, nil
	}
	if number, ok := value.(json.Number); ok {
		parsed, err := number.Int64()
		if err != nil || parsed < positiveMinimum || parsed > workItemMaximum {
			return 0, true, fmt.Errorf("%s must be a positive whole number", key)
		}
		return parsed, true, nil
	}
	number, ok := value.(float64)
	if !ok || number != math.Trunc(number) || number < positiveMinimum || number > workItemMaximum {
		return 0, true, fmt.Errorf("%s must be a positive whole number", key)
	}
	return int64(number), true, nil
}

func objectArg(args map[string]any, key string) (map[string]any, bool, error) {
	value, ok := args[key]
	if !ok || value == nil {
		return nil, false, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, true, fmt.Errorf("%s must be an object", key)
	}
	return object, true, nil
}

func writeField(dir, name, text string) (string, error) {
	f, err := os.CreateTemp(dir, name+"-")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return "", err
	}
	_, err = f.WriteString(text)
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	return path, closeErr
}

func (h *handler) parentWaiting(ctx context.Context, args map[string]any) (string, error) {
	if h.oauth != nil {
		return h.duetParentWaiting(ctx, args)
	}
	if err := onlyFixed(args, "limit", "continue"); err != nil {
		return "", err
	}
	limit, has, err := intArg(args, "limit")
	if err != nil {
		return "", err
	}
	if !has {
		limit = 100
	}
	if limit < 1 || limit > 100 {
		return "", errors.New("limit must be between 1 and 100")
	}
	cursor, cursorSet, err := strArg(args, "continue")
	if err != nil || cursorSet && !parentCursorOK(cursor) {
		return "", errors.New("the continuation is not valid")
	}
	list, err := h.op.ListParentNotes(ctx, apiv1.ParentNotesInbox, limit, cursor, true)
	if err != nil {
		return "", plainRefusal(err)
	}
	return formatParentWaiting(list, false), nil
}

func (h *handler) parentRead(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args, "name"); err != nil {
		return "", err
	}
	name, ok, err := strArg(args, "name")
	if err != nil || !ok || !parentNoteNameOK(name) {
		return "", errors.New("parent_read requires a note name")
	}
	msg, err := h.op.ReadParentNote(ctx, name)
	if err != nil {
		return "", plainRefusal(err)
	}
	if h.oauth != nil && (msg.Name != name ||
		(!isDuetNoteParty(msg.CallerSender) && !isDuetNoteParty(msg.CallerRecipient)) ||
		(msg.Kind == apiv1.InboxKindReply && msg.CallerRecipient != nil && !h.duetReplyMatches(ctx, msg.InboxMetadata))) {
		return "", errors.New("refused: no verified note matched the name")
	}
	auditSession(ctx, msg.Sender.Name)
	return formatParentRecord(msg.InboxMetadata, msg.Text, h.oauth != nil), nil
}

func (h *handler) parentAnswer(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args, "name", "key", "text"); err != nil {
		return "", err
	}
	name, ok, err := strArg(args, "name")
	if err != nil || !ok || !parentNoteNameOK(name) {
		return "", errors.New("parent_answer requires a note name")
	}
	key, keyOK, err := strArg(args, "key")
	if err != nil || !keyOK || !parentKeyOK(key) {
		return "", errors.New("parent_answer requires a key")
	}
	text, textOK, err := strArg(args, "text")
	if err != nil || !textOK || !parentTextOK(text) {
		return "", errors.New("parent_answer requires 1 to 16384 UTF-8 bytes")
	}
	if err := h.admitDuetWrite(ctx); err != nil {
		return "", err
	}
	result, err := h.op.AnswerParentNote(ctx, name, apiv1.AnswerParentRequest{Key: key, Text: text})
	if err != nil {
		return "", plainRefusal(err)
	}
	auditSession(ctx, result.Message.Recipient.Name)
	return formatParentRecord(result.Message, text, h.oauth != nil), nil
}

func (h *handler) parentSend(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args, "session", "key", "text"); err != nil {
		return "", err
	}
	session, ok, err := strArg(args, "session")
	if err != nil || !ok || !parentSessionOK(session) || h.oauth != nil && !duetSessionNameOK(session) {
		return "", errors.New("parent_send requires a session name")
	}
	key, keyOK, err := strArg(args, "key")
	if err != nil || !keyOK || !parentKeyOK(key) {
		return "", errors.New("parent_send requires a key")
	}
	text, textOK, err := strArg(args, "text")
	if err != nil || !textOK || !parentTextOK(text) {
		return "", errors.New("parent_send requires 1 to 16384 UTF-8 bytes")
	}
	if err := h.admitDuetWrite(ctx); err != nil {
		return "", err
	}
	var recipientUID string
	if h.oauth != nil {
		s, err := h.op.Get(ctx, session)
		if errors.Is(err, agentrun.ErrOperatorAnswerUnavailable) {
			return "", err
		}
		if err != nil || !ownsDuetSession(s, session) {
			return "", errors.New("refused: no session owned by this caller matches the name")
		}
		recipientUID = s.UID
		auditSession(ctx, session)
	}
	result, err := h.op.SendParentNote(ctx, apiv1.TellParentRequest{Session: session, Key: key, Text: text})
	if err != nil {
		return "", plainRefusal(err)
	}
	if h.oauth != nil && (!isDuetNoteParty(result.Message.CallerSender) || !isPlainParentNote(result.Message) ||
		!parentNoteNameOK(result.Message.Name) || result.Message.UID == "" ||
		result.Message.Recipient.Name != session || result.Message.Recipient.UID != recipientUID) {
		return "", errors.New("the operator did not confirm a message to this session")
	}
	return formatParentRecord(result.Message, text, h.oauth != nil), nil
}

func formatParentWaiting(list apiv1.InboxList, duet bool) string {
	var b strings.Builder
	if len(list.Items) == 0 {
		if list.Continue != "" {
			b.WriteString("notes: none on this page\n")
		} else {
			b.WriteString("notes: none\n")
		}
	}
	for i, item := range list.Items {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "name: %s\nkind: %s\nage: %s\n", item.Name, parentKindLabel(item.Kind), parentAge(item.CreatedAt))
		if duet && item.InReplyTo != nil {
			fmt.Fprintf(&b, "inReplyTo: %s\ninReplyToUID: %s\n", item.InReplyTo.Name, item.InReplyTo.UID)
		}
	}
	if list.Continue != "" && parentCursorOK(list.Continue) {
		label := "continue"
		if duet {
			label = "reply_continue"
		}
		fmt.Fprintf(&b, "%s: %s\n", label, list.Continue)
	}
	return b.String()
}

func formatParentRecord(m apiv1.InboxMetadata, text string, duet bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "name: %s\nkind: %s\n", m.Name, parentKindLabel(m.Kind))
	if duet {
		fmt.Fprintf(&b, "uid: %s\n", m.UID)
	}
	writeParentParty(&b, "sender", m.Sender, m.CallerSender, duet)
	writeParentParty(&b, "recipient", m.Recipient, m.CallerRecipient, duet)
	if m.InReplyTo != nil && m.InReplyTo.Name != "" {
		fmt.Fprintf(&b, "inReplyTo: %s\n", m.InReplyTo.Name)
		if duet {
			fmt.Fprintf(&b, "inReplyToUID: %s\n", m.InReplyTo.UID)
		}
	}
	b.WriteByte('\n')
	if duet {
		quoted, _ := json.Marshal(scrubDuet(text, ""))
		b.WriteString("text: ")
		b.Write(quoted)
	} else {
		b.WriteString(text)
	}
	return b.String()
}

func writeParentParty(b *strings.Builder, label string, session apiv1.TaskClaimOwner, caller *apiv1.InboxCaller, duet bool) {
	var value string
	if caller != nil {
		value = caller.ServiceAccount
	} else if session.Name != "" {
		value = session.Namespace + "/" + session.Name
	}
	if value != "" {
		if duet {
			value = otherCallerPattern.ReplaceAllString(value, "[redacted]")
		}
		fmt.Fprintf(b, "%s: %s\n", label, value)
	}
}

func parentKindLabel(kind string) string {
	if kind == "" {
		return "plain"
	}
	return kind
}

// parentAge is the whole seconds, minutes, hours or days since the note was stored.
func parentAge(created time.Time) string {
	if created.IsZero() {
		return "0s"
	}
	d := time.Since(created)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func parentCursorOK(cursor string) bool {
	if len(cursor) < 2 || len(cursor) > parentContinuationMax || (cursor[:2] != "0:" && cursor[:2] != "1:") {
		return false
	}
	return utf8.ValidString(cursor) && !strings.ContainsAny(cursor, "\x00\r\n")
}

func parentNoteNameOK(name string) bool {
	rest, ok := strings.CutPrefix(name, "message.")
	if !ok {
		return false
	}
	left, right, ok := strings.Cut(rest, ".")
	if !ok || len(left) != 32 || len(right) != 32 {
		return false
	}
	return parentHex(left) && parentHex(right)
}

func parentHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func parentSessionOK(name string) bool {
	return name != "" && len(name) <= 253 && utf8.ValidString(name) && !strings.ContainsAny(name, "/ \t\r\n\x00")
}

func parentKeyOK(key string) bool {
	return key != "" && len(key) <= 128 && utf8.ValidString(key) && !strings.ContainsAny(key, "\x00\r\n")
}

func parentTextOK(text string) bool {
	return text != "" && len(text) <= 16<<10 && utf8.ValidString(text)
}
