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
	duetCommentWireSize = 6 * (duetCommentBytes*duetCommentCount + opworkOutputCap)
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

	argv = append(argv, "--comments-json", opt("output-limit", strconv.Itoa(opworkOutputCap)), opt("comment-limit", strconv.Itoa(duetCommentBytes)))
	raw, err := h.work.run(ctx, duetCommentWireSize, true, "", argv...)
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
	const more = "  [more activities or comments may exist]"
	text := strings.Join(board.Lines, "\n") + "\n  comments:"
	if len(text)+len(more)+1 > opworkOutputCap {
		return "", errors.New("the item metadata exceeds the output cap")
	}
	for _, row := range board.Comments {
		line := formatDuetBoardComment(row, redact, true)
		if len(text)+len(line)+len(more)+2 > opworkOutputCap {
			board.More = true
			break
		}
		text += "\n" + line
	}
	if board.More {
		text += "\n" + more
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
