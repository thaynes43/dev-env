package frontdoor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	duetCommentBytes    = 16 << 10
	duetCommentCount    = 10
	duetCommentPreview  = 280
	duetCommentWireSize = 6*(duetCommentBytes+256)*duetCommentCount + 4096
	// agent-api.py accepts up to 8 MiB for the complete work item. opwork
	// projects each displayed value once, with a small fixed text envelope.
	duetItemWireSize = 8<<20 + 4096
)

type duetBoardComment struct {
	ID        int64  `json:"id"`
	CreatedAt string `json:"createdAt"`
	Author    string `json:"author"`
	Text      string `json:"text"`
	OverLimit bool   `json:"overLimit"`
}

func (h *handler) duetShowBoard(ctx context.Context, argv []string, comment int64, redact func(string) string) (string, error) {
	if comment > 0 {
		argv = append(argv, opt("comment-id", strconv.FormatInt(comment, 10)), opt("comment-limit", strconv.Itoa(duetCommentBytes)))
		raw, err := h.work.run(ctx, 6*duetCommentBytes+4096, true, "", argv...)
		if err != nil {
			return raw, err
		}
		var row duetBoardComment
		if json.Unmarshal([]byte(raw), &row) != nil || row.ID != comment || row.OverLimit || len(row.Text) > duetCommentBytes {
			return "", errors.New("the full comment could not be read within its size limit")
		}
		text := formatDuetBoardComment(row, redact, false)
		if len(text) > opworkOutputCap {
			return "", errors.New("the full comment exceeds the output cap")
		}
		return text, nil
	}

	argv = append(argv, "--comments-json", opt("comment-limit", strconv.Itoa(duetCommentBytes)))
	raw, err := h.work.run(ctx, duetItemWireSize+duetCommentWireSize, true, "", argv...)
	if err != nil {
		return raw, err
	}
	var board struct {
		Lines    []string           `json:"lines"`
		Comments []duetBoardComment `json:"comments"`
		More     bool               `json:"more"`
	}
	if json.Unmarshal([]byte(raw), &board) != nil || len(board.Lines) == 0 || len(board.Comments) > duetCommentCount {
		return "", errors.New("the tracker returned an unreadable comment view")
	}
	const (
		more      = "\n  [more activities or comments may exist]"
		heading   = "\n  comments:"
		truncated = "\n[truncated]"
	)
	// opwork puts the lock, owner and status before the subject and fields.
	// Redact the complete item text before emitting any bounded prefix.
	text := redact(strings.Join(board.Lines, "\n"))
	limit := opworkOutputCap - len(heading) - len(more)
	if len(text) > limit {
		limit -= len(truncated)
		if len(board.Comments) != 0 {
			// Keep room for the newest comment even when an item field fills the reply.
			limit -= min(1+len(formatDuetBoardComment(board.Comments[0], redact, true)), opworkOutputCap/4)
		}
		for !utf8.RuneStart(text[limit]) {
			limit--
		}
		text = text[:limit] + truncated
	}
	text += heading
	for _, row := range board.Comments {
		line := "\n" + formatDuetBoardComment(row, redact, true)
		if len(text)+len(line)+len(more) > opworkOutputCap {
			board.More = true
			break
		}
		text += line
	}
	if board.More {
		text += more
	}
	return text, nil
}

func formatDuetBoardComment(row duetBoardComment, redact func(string) string, preview bool) string {
	// Redact the complete text before choosing an excerpt. Keep author and
	// comment text as JSON strings so neither can introduce metadata lines.
	author, authorCut := clipDuetComment(redact(row.Author), 80)
	text, cut := redact(row.Text), false
	if preview {
		text, cut = clipDuetComment(text, duetCommentPreview)
	}
	quotedAuthor := quoteDuetComment(author, authorCut)
	quotedText := quoteDuetComment(text, cut)
	if row.OverLimit {
		quotedText = "[comment exceeds the size limit]"
	}
	return fmt.Sprintf("  [%d %s] %s %s", row.ID, row.CreatedAt, quotedAuthor, quotedText)
}

func quoteDuetComment(text string, cut bool) string {
	quoted, _ := json.Marshal(text)
	if cut {
		return string(quoted) + " [truncated]"
	}
	return string(quoted)
}

func clipDuetComment(text string, limit int) (string, bool) {
	if utf8.RuneCountInString(text) <= limit {
		return text, false
	}
	lastSpace, n := 0, 0
	for i, r := range text {
		if n > limit {
			break
		}
		if unicode.IsSpace(r) {
			lastSpace = i
		}
		n++
	}
	return strings.TrimRightFunc(text[:lastSpace], unicode.IsSpace), true
}
