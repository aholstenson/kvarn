package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/scm"
	"github.com/aholstenson/kvarn/internal/session"
)

// prRevision is what revising a pull request's title and description after a
// follow-up commit needs.
type prRevision struct {
	sessionID string
	project   string
	pr        *prTarget
	forgeImpl forge.Forge
	cloneURL  string
	creds     scm.CredentialSource
	reviser   agent.PullRequestReviser
	// byRequest marks a revision the user asked for with the submit. It may
	// change text that a person wrote.
	byRequest bool
	// footer renders the operator's footer for a revised title and
	// description, so the footer a revised body carries is rendered against the
	// text it sits under, the same way a new pull request's is.
	footer func(title, description string) string
	log    *slog.Logger
}

// revisePullRequestText brings the title and description of a pull request
// kvarn opened in step with the follow-up commit just pushed onto it. It
// returns a line for the follow-up comment that says what it did, or "" when
// there is nothing worth saying.
//
// A squash merge takes its message from the title and description. Without
// this they keep describing the first attempt, and every change review asked
// for is missing from the history the merge writes.
//
// Two rules keep it from overwriting anything a person wrote:
//
//   - The pull request must be kvarn's: some session on record wrote its text.
//     A pull request a person opened has no such session.
//   - Each field is rewritten only while the forge still holds exactly what
//     kvarn last wrote there. A person who edits the title keeps their title,
//     and the body is still revised if it is untouched.
//
// A revision the user asked for (prRevision.byRequest) ignores both rules,
// because the user decided that the text must change. It is still a
// revision of the current text, so what a person wrote stays where it is
// still correct. Only a field that it wrote becomes kvarn's record, so later
// revisions follow the two rules again from that text. A field that it did
// not write keeps the record it had, because a person's text that the
// request left as it was is still the person's.
//
// An empty field in the record means that kvarn has no record of that
// field, for example the title of a person's pull request whose description
// a request revised. Such a field is never kvarn's to change.
//
// Nothing here fails the run. The commit has already landed, and text that is
// out of date is a smaller problem than a run reported as failed after its work
// was delivered.
func (s *Service) revisePullRequestText(ctx context.Context, in prRevision) string {
	log := in.log
	// failed is the line for a revision that could not finish. A revision
	// the user asked for must say that it did not happen; a revision on its
	// own keeps quiet, as the text simply stays.
	failed := func(reason string) string {
		if in.byRequest {
			return prRevisionSkippedNote(reason)
		}
		return ""
	}
	written, err := s.lastWrittenPRText(ctx, in.project, in.pr.ref)
	if err != nil {
		log.Warn("could not look up the pull request text kvarn wrote; leaving it alone", "error", err)
		return failed("kvarn could not read its record of the text")
	}
	if written == nil && !in.byRequest {
		log.Info("leaving the pull request text alone: no session on record wrote it")
		return ""
	}

	// The record moves to this session whatever happens below, so the newest
	// session on the pull request always holds it. Retention prunes old
	// sessions first, and a pull request that stays active must not lose its
	// record because the session that opened it was pruned.
	var record *session.PullRequestText
	if written != nil {
		cp := *written
		record = &cp
	}
	defer func() {
		if record == nil {
			return
		}
		if err := s.sessionMgr.SetPullRequestWritten(context.WithoutCancel(ctx), in.sessionID, *record); err != nil {
			log.Warn("failed to record the pull request text", "error", err)
		}
	}()

	getOpts := forge.GetPROpts{RepoURL: in.cloneURL, PRRef: in.pr.ref, Credentials: in.creds}
	current, err := in.forgeImpl.GetPullRequest(ctx, getOpts)
	if err != nil {
		log.Warn("could not read the pull request; leaving its text alone", "error", err)
		return failed("kvarn could not read the pull request")
	}
	// A field with a record that the forge no longer holds was edited by
	// hand. A field without a record was never kvarn's, so the note says
	// nothing about it.
	titleKnown := written != nil && written.Title != ""
	bodyKnown := written != nil && written.Body != ""
	titleOurs := titleKnown && samePRText(current.Title, written.Title)
	bodyOurs := bodyKnown && samePRText(current.Body, written.Body)
	if !titleOurs && !bodyOurs && !in.byRequest {
		log.Info("leaving the pull request text alone: no field is still the text kvarn wrote")
		return prRevisionNote(false, false, titleKnown, bodyKnown)
	}

	// The revision starts from the description without its footer when the
	// body is still kvarn's. A body a person edited is shown as it is: as
	// context for the title only, or, when the user asked for the revision,
	// as the text to revise.
	description := withoutWrittenFooter(current.Body, written)
	if bodyOurs {
		description = written.Description
	}
	titleMayChange, bodyMayChange := titleOurs || in.byRequest, bodyOurs || in.byRequest
	diff, err := in.forgeImpl.GetPullRequestDiff(ctx, getOpts)
	if err != nil {
		log.Warn("could not read the pull request diff; revising without it", "error", err)
		diff = ""
	}
	revised, err := in.reviser.RevisePullRequest(ctx, agent.PullRequestRevision{
		Title:       current.Title,
		Description: description,
		Diff:        diff,
	})
	if err != nil {
		log.Warn("could not revise the pull request text; leaving it alone", "error", err)
		return failed("the agent could not write the revised text")
	}

	// Read again before writing. The revision was a model call, and a person
	// may have edited the text while it ran.
	latest, err := in.forgeImpl.GetPullRequest(ctx, getOpts)
	if err != nil {
		log.Warn("could not read the pull request again; leaving its text alone", "error", err)
		return failed("kvarn could not read the pull request")
	}
	titleMayChange = titleMayChange && samePRText(latest.Title, current.Title)
	bodyMayChange = bodyMayChange && samePRText(latest.Body, current.Body)

	update := forge.UpdatePROpts{RepoURL: in.cloneURL, PRRef: in.pr.ref, Credentials: in.creds}
	title := strings.TrimSpace(revised.Title)
	// The footer renders against the title the pull request will carry, which
	// is the person's own when the title is not kvarn's to change.
	finalTitle := latest.Title
	if titleMayChange && title != "" && !samePRText(title, latest.Title) {
		update.Title = &title
		finalTitle = title
	}
	// The description is compared without the footer. The footer names the
	// run that wrote it, so it differs on every run, and a body rewritten only
	// to change it would be noise in the pull request's history.
	body := coding.ApplyFooter(revised.Description, in.footer(finalTitle, revised.Description))
	if bodyMayChange && strings.TrimSpace(revised.Description) != "" &&
		!samePRText(revised.Description, description) {
		update.Body = &body
	}

	if in.byRequest && (!titleMayChange || !bodyMayChange) {
		// A person changed the text while the revision ran. Their change is
		// newer than the request, so nothing is written.
		log.Info("leaving the pull request text alone: it changed while the revision ran")
		return failed("a person edited it while the agent revised it")
	}
	titleEdited, bodyEdited := titleKnown && !titleMayChange, bodyKnown && !bodyMayChange
	if update.Title == nil && update.Body == nil {
		// Nothing was written, so the record stays as it was: a request
		// that found the text still accurate does not make a person's text
		// kvarn's.
		log.Info("pull request text is still accurate; leaving it as it is")
		if in.byRequest {
			return prRevisionRequestedNote(false, false)
		}
		return prRevisionNote(false, false, titleEdited, bodyEdited)
	}
	if err := in.forgeImpl.UpdatePullRequest(ctx, update); err != nil {
		log.Warn("failed to update the pull request text", "error", err)
		return failed("the forge refused the update")
	}
	// Only the fields written here go into the record. A request on a pull
	// request without a record starts one with only those fields.
	if record == nil {
		record = &session.PullRequestText{}
	}
	if update.Title != nil {
		record.Title = title
	}
	if update.Body != nil {
		record.Body = body
		record.Description = revised.Description
	}
	log.Info("updated the pull request text",
		"title", update.Title != nil, "description", update.Body != nil, "by_request", in.byRequest)
	if in.byRequest {
		return prRevisionRequestedNote(update.Title != nil, update.Body != nil)
	}
	return prRevisionNote(update.Title != nil, update.Body != nil, titleEdited, bodyEdited)
}

// lastWrittenPRText returns the pull request text the newest session on record
// wrote, or nil when no session wrote any.
func (s *Service) lastWrittenPRText(ctx context.Context, project, prRef string) (*session.PullRequestText, error) {
	sessions, err := s.sessionMgr.List(ctx, session.SessionFilter{Project: project, PRRef: prRef})
	if err != nil {
		return nil, err
	}
	// The listing is newest first.
	for _, sess := range sessions {
		if sess.PullRequestWritten != nil {
			return sess.PullRequestWritten, nil
		}
	}
	return nil, nil
}

// samePRText reports whether two pull request texts are the same once line
// endings and surrounding whitespace are ignored. A forge's web editor can
// save line endings differently from how the API wrote them, and that alone is
// not a person changing the text.
func samePRText(a, b string) bool {
	return normalizePRText(a) == normalizePRText(b)
}

func normalizePRText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

// prRevisionNote is the line the follow-up comment carries about the pull
// request text: what was updated, and what was left alone because a person
// edited it. Silence about a field means it was still accurate.
func prRevisionNote(titleUpdated, bodyUpdated, titleEdited, bodyEdited bool) string {
	var parts []string
	if updated := prFieldNames(titleUpdated, bodyUpdated); updated != "" {
		parts = append(parts, fmt.Sprintf("Updated the pull request %s to match the change as it is now.", updated))
	}
	if edited := prFieldNames(titleEdited, bodyEdited); edited != "" {
		verb, pronoun := "was", "it as it is"
		if titleEdited && bodyEdited {
			verb, pronoun = "were", "them as they are"
		}
		parts = append(parts, fmt.Sprintf("The %s %s edited by hand, so this run left %s.", edited, verb, pronoun))
	}
	return strings.Join(parts, " ")
}

// prRevisionRequestedNote is the line the follow-up comment carries about a
// revision the user asked for. It names the request, because without it a
// reader of the pull request cannot tell why kvarn changed text that a
// person wrote.
func prRevisionRequestedNote(titleUpdated, bodyUpdated bool) string {
	if updated := prFieldNames(titleUpdated, bodyUpdated); updated != "" {
		return fmt.Sprintf("At the user's request, kvarn replaced the pull request %s "+
			"with a revision that matches the change as it is now.", updated)
	}
	return "At the user's request, kvarn checked the pull request title and description. " +
		"They still match the change, so they stay as they are."
}

// prRevisionSkippedNote is the line for a revision the user asked for that
// did not happen, with the reason.
func prRevisionSkippedNote(reason string) string {
	return fmt.Sprintf("The pull request title and description were not revised as the user asked: %s.", reason)
}

// withoutWrittenFooter removes the footer kvarn added under its last
// description from body, when body still ends with it. A person who edits a
// description kvarn wrote usually keeps that footer, and a revision of the
// body must not carry it as text, because a new footer goes under the
// revised description.
func withoutWrittenFooter(body string, written *session.PullRequestText) string {
	if written == nil {
		return body
	}
	footer := strings.TrimSpace(strings.TrimPrefix(normalizePRText(written.Body), normalizePRText(written.Description)))
	if footer == "" || footer == normalizePRText(written.Body) {
		return body
	}
	text := normalizePRText(body)
	if !strings.HasSuffix(text, footer) {
		return body
	}
	return strings.TrimSpace(strings.TrimSuffix(text, footer))
}

func prFieldNames(title, body bool) string {
	switch {
	case title && body:
		return "title and description"
	case title:
		return "title"
	case body:
		return "description"
	default:
		return ""
	}
}
