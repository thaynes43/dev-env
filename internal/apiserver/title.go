package apiserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessiontitle"
)

// Only call this for fresh ordinary creates and the operator standby.
// Never recalculate a title on replay, a later clear or a pod replacement.
func needsClaudeTitle(spec v1alpha1.AgentSessionSpec) bool {
	return spec.Agent == v1alpha1.AgentClaude && spec.Mode == v1alpha1.ModeRemote &&
		spec.Title == "" && spec.Restore == "" && spec.Caller == ""
}

// claudeLaunchTitle uses only a public display label and the same instant
// and collision number as generatedName. Never mine the handoff for a role.
func claudeLaunchTitle(label string, created time.Time, attempt int) string {
	suffix := created.UTC().Format(" · 2 Jan 15:04:05Z")
	if attempt > 1 {
		suffix += fmt.Sprintf(" #%d", attempt)
	}
	// Repository names are ASCII. Leave room for the distinguishing suffix
	// even when two repositories share a long prefix.
	label = strings.TrimSpace(nameUnsafe.ReplaceAllString(strings.ToLower(label), " "))
	if label == "" {
		label = "session"
	}
	const maxLabel = 26 // 48 minus " · 31 Dec 23:59:59Z #9"
	if len(label) > maxLabel {
		label = strings.TrimSpace(label[:maxLabel-7]) + "-" + sessiontitle.HashPrefix(label)[:6]
	}
	label = strings.ToUpper(label[:1]) + label[1:]
	if sessiontitle.Validate(label+suffix) != "" {
		// A repository name can contain a reserved selection phrase.
		return "Session " + sessiontitle.HashPrefix(label)[:6] + suffix
	}
	return label + suffix
}

const maxTitleBody = 4096

// setTitle serves PUT /v1/sessions/{name}/title (DESIGN-065 rules 8.1 and 8.2,
// ADR-027). It writes the annotation dev-env.haynesops.com/title. spec.title
// stays as it was at create.
func (s *Server) setTitle(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	key, err := s.sessionKey(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Title  *string `json:"title"`
		Expect *string `json:"expect"`
	}
	if err := decodeJSON(w, r, maxTitleBody, &req, true); err != nil {
		return 0, nil, err
	}
	if req.Title == nil || req.Expect == nil {
		return 0, nil, invalid(fieldError("title", "title and expect are required"))
	}
	title := *req.Title
	if reason := sessiontitle.Validate(title); reason != "" {
		fe := fieldError("title", "%s", sessiontitle.Explain(reason))
		fe.Reason = reason
		return 0, nil, invalid(fe)
	}
	for range 5 {
		var sess v1alpha1.AgentSession
		if err := s.Live.Get(ctx, key, &sess); err != nil {
			if c.kind == kindCoordinator {
				return 0, nil, coordinatorDenied()
			}
			return 0, nil, fromKubeError(err, "session "+key.Name)
		}
		if err := s.allowTitle(ctx, c, &sess); err != nil {
			return 0, nil, err
		}
		if !sess.DeletionTimestamp.IsZero() {
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict,
				"session %s is being reaped: rescued, suspended and archived; a reap is final", sess.Name)
		}
		if sess.Spec.Caller != "" {
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict,
				"session %s is summoned and takes no title", sess.Name)
		}
		effective, ignored := sessionEffectiveTitle(&sess)
		if effective != *req.Expect {
			return 0, nil, conflictReason("title_changed",
				"title_changed: the stored title is not the one this request read, so nothing was written")
		}
		stored, present := titleAnnotation(&sess)
		if (present && !ignored && stored == title) || (!present && sess.Spec.Title == title) {
			return http.StatusOK, s.titleView(&sess), nil
		}
		if at, ok := titleSetAt(sess.Annotations); ok && s.now().Sub(at) < time.Minute {
			return 0, nil, tooManyRequests("a session title can change once a minute")
		}
		orig := sess.DeepCopy()
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[v1alpha1.AnnotationTitle] = title
		sess.Annotations[v1alpha1.AnnotationTitleSetBy] = c.String()
		sess.Annotations[v1alpha1.AnnotationTitleSetAt] = s.now().UTC().Format(time.RFC3339)
		err := s.Client.Patch(ctx, &sess, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return 0, nil, fromKubeError(err, "session "+key.Name)
		}
		s.Log.Info("session title set", "session", sess.Name, "caller", c.String(), "titleHash", sessiontitle.HashPrefix(titleTarget(sess.Spec.Model, title, sess.Name)))
		return http.StatusOK, s.titleView(&sess), nil
	}
	return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "session %s kept changing; try again", key.Name)
}

// titleView is the title route's answer. It says "off" whenever the flag does
// not name the session, with or without a recorded change, so agent-run title
// can say that the text is recorded and will not be typed. Only an agent-run
// that knows this route reads the answer, so the key breaks no older reader.
func (s *Server) titleView(sess *v1alpha1.AgentSession) apiv1.Session {
	v := view(sess, false)
	if !s.TitleRename.Allows(sess.Name) {
		v.TitleRename = "off"
	}
	return v
}

// titleTarget is the composed title, or the session name when the role text
// is cleared. The audit hash is of this string, never of a log line's text.
func titleTarget(model, title, name string) string {
	if title == "" {
		return name
	}
	return sessiontitle.Compose(model, title)
}

func sessionEffectiveTitle(sess *v1alpha1.AgentSession) (string, bool) {
	raw, present := titleAnnotation(sess)
	return sessiontitle.Effective(raw, present, sess.Spec.Title)
}

func titleAnnotation(sess *v1alpha1.AgentSession) (string, bool) {
	if sess == nil || sess.Annotations == nil {
		return "", false
	}
	raw, present := sess.Annotations[v1alpha1.AnnotationTitle]
	return raw, present
}

func titleSetAt(ann map[string]string) (time.Time, bool) {
	raw := ann[v1alpha1.AnnotationTitleSetAt]
	if raw == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// allowTitle is the access table of DESIGN-065 rule 8.2. The target itself
// is refused before any other session rule.
func (s *Server) allowTitle(ctx context.Context, c *caller, sess *v1alpha1.AgentSession) error {
	if c == nil {
		return forbidden("this caller may not set a session title")
	}
	if c.kind == kindSession && c.session != nil && c.session.Name == sess.Name {
		return forbidden("a session may not set its own title")
	}
	switch c.kind {
	case kindHuman, kindClient:
		return nil
	case kindSession:
		if s.isWorkbenchSession(c) {
			return nil
		}
		if c.session != nil && sess.Spec.Parent == c.session.Name {
			return nil
		}
		return forbidden("a session may set the title of its own children only")
	case kindCoordinator:
		if sess.Spec.Parent != c.parent || sess.UID == "" {
			return coordinatorDenied()
		}
		return s.authorizeChildMutation(ctx, sess, c)
	default:
		return forbidden("this caller may not set a session title")
	}
}
