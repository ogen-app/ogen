package campaign_assistant

import (
	"fmt"

	"github.com/ogen-app/ogen/src/genkit/flows/consistency"
)

// Action values of CampaignAssistantResponse.Action set by the server.
const (
	actionAnswered           = "answered"
	actionContentPlan        = "content_plan_generated"
	actionBriefEnriched      = "brief_enriched"
	actionPostsGenerated     = "posts_generated"
	actionPostDrafted        = "post_drafted"
	actionDatesUpdated       = "dates_updated"
	actionGoalUpdated        = "goal_updated"
	actionPostsRedistributed = "posts_redistributed"
	actionBriefReviewed      = "brief_reviewed"
	actionPostsReviewed      = "posts_reviewed"
)

// outcome is a tool result committed this turn. Outcomes are authoritative
// over the model's envelope, so a terse reply cannot mask work that ran.
type outcome struct {
	action string
	// explanation is used when the model gave none.
	explanation string
	// attach copies the result onto the response; nil when the event is the
	// only place the result goes.
	attach  func(*CampaignAssistantResponse)
	event   SSEEventKind
	payload any
	// readOnly marks a review that changed nothing. A turn that also wrote is
	// labelled by the write, since the action is how a destructive change on a
	// campaign (which has no version history) is recognised later.
	readOnly bool
}

// outcomes lists the committed tool results in a fixed order. The first one
// supplies the fallback explanation; turnAction picks the action. An empty
// slice means no tool committed anything.
func (st *requestState) outcomes() []outcome {
	var out []outcome
	if r := st.contentPlanResult; r != nil {
		out = append(out, contentPlanOutcome(r))
	}
	if r := st.briefResult; r != nil {
		out = append(out, outcome{
			action:      actionBriefEnriched,
			explanation: "I enriched the campaign brief and saved it to the campaign.",
			attach:      func(resp *CampaignAssistantResponse) { resp.Brief = r },
			event:       SSEEventEnrichBriefComplete,
			payload:     EnrichBriefCompleteEventPayload{Applied: r.Applied, UndoID: r.UndoID},
		})
	}
	if r := st.generatedPostsResult; r != nil {
		out = append(out, generatedPostsOutcome(r))
	}
	if r := st.draftPostResult; r != nil {
		out = append(out, draftPostOutcome(r))
	}
	if r := st.datesResult; r != nil {
		out = append(out, datesOutcome(r))
	}
	if r := st.platformsResult; r != nil {
		out = append(out, platformsOutcome(r))
	}
	if r := st.goalResult; r != nil {
		out = append(out, outcome{
			action:      actionGoalUpdated,
			explanation: fmt.Sprintf("Set the campaign's goal to %d posts per %s (%d in all).", r.PerPeriod, r.Cadence, r.Target),
			attach:      func(resp *CampaignAssistantResponse) { resp.Goal = r },
			event:       SSEEventGoalUpdated,
			payload:     *r,
		})
	}
	if r := st.redistributeResult; r != nil {
		out = append(out, redistributeOutcome(r))
	}
	if r := st.briefReviewResult; r != nil && st.briefReviewOut != nil {
		out = append(out, briefReviewOutcome(r, st.briefReviewOut))
	}
	if r := st.postsReviewResult; r != nil && st.postsReviewOut != nil {
		out = append(out, postsReviewOutcome(r, st.postsReviewOut))
	}
	return out
}

// turnAction labels a turn by its last committed write, or by its last review
// when nothing was written. "" means no tool committed anything. writes is in
// commit order; outs is in the fixed outcomes order and only decides the label
// when no write was recorded.
func turnAction(outs []outcome, writes []string) string {
	if len(writes) > 0 {
		return writes[len(writes)-1]
	}
	action, wrote := "", false
	for _, o := range outs {
		if o.action == "" {
			continue
		}
		if !o.readOnly || !wrote {
			action = o.action
		}
		wrote = wrote || !o.readOnly
	}
	return action
}

func contentPlanOutcome(r *ContentPlanResult) outcome {
	explanation := fmt.Sprintf("I planned %d idea(s) for this campaign. Pick the ones worth making and compile or draft them into posts.", r.IdeaCount)
	if r.IdeaCount == 0 {
		explanation = "I couldn't plan any ideas for this campaign."
	}
	return outcome{
		action:      actionContentPlan,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.ContentPlan = r },
		event:       SSEEventContentPlanComplete,
		payload:     ContentPlanCompleteEventPayload{IdeaCount: r.IdeaCount, Warnings: r.Warnings, Grounding: r.Grounding},
	}
}

func generatedPostsOutcome(r *GeneratedPostsResult) outcome {
	explanation := fmt.Sprintf("I planned %d idea(s) for the campaign.", r.IdeaCount)
	if r.IdeaCount == 0 {
		explanation = "I couldn't plan any ideas for that request."
	}
	return outcome{
		action:      actionPostsGenerated,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.GeneratedPosts = r },
		event:       SSEEventGeneratePostsComplete,
		payload:     GeneratePostsCompleteEventPayload{IdeaCount: r.IdeaCount, Warnings: r.Warnings, Grounding: r.Grounding, UndoID: r.UndoID},
	}
}

func draftPostOutcome(r *DraftPostResult) outcome {
	explanation := fmt.Sprintf("I drafted %d post(s) from your research, ready for review.", r.PostCount)
	if r.PostCount == 0 {
		explanation = "I couldn't draft a post from that research."
	}
	return outcome{
		action:      actionPostDrafted,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.DraftedPosts = r },
		event:       SSEEventDraftPostComplete,
		payload:     DraftPostCompleteEventPayload{PostCount: r.PostCount, Warnings: r.Warnings},
	}
}

func datesOutcome(r *DatesResult) outcome {
	explanation := fmt.Sprintf("Updated the campaign dates to %s – %s.", r.StartDate, r.EndDate)
	if r.EndDate == "" {
		explanation = fmt.Sprintf("The campaign now starts %s and runs on with no end date.", r.StartDate)
	}
	if r.PostsOutsideRange > 0 {
		explanation += fmt.Sprintf(" %d draft/ready post(s) now fall outside the new range — want me to redistribute them?", r.PostsOutsideRange)
	}
	return outcome{
		action:      actionDatesUpdated,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.Dates = r },
		event:       SSEEventDatesUpdated,
		payload:     DatesUpdatedEventPayload{StartDate: r.StartDate, EndDate: r.EndDate, PostsOutsideRange: r.PostsOutsideRange, UndoID: r.UndoID},
	}
}

func redistributeOutcome(r *RedistributeResult) outcome {
	explanation := fmt.Sprintf("Redistributed %d post(s) across the campaign timeline.", r.PostsUpdated)
	if r.PostsUpdated == 0 {
		explanation = "There were no draft or ready-for-publish posts to redistribute."
	}
	return outcome{
		action:      actionPostsRedistributed,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.Redistribute = r },
		event:       SSEEventPostsRedistributed,
		payload:     PostsRedistributedEventPayload{PostsUpdated: r.PostsUpdated},
	}
}

// briefReviewOutcome reports the brief's review as the tool returned it:
// the open findings, the dismissed ones left out. r is the flow's, for
// whether the brief is consistent.
func briefReviewOutcome(r *consistency.BriefReview, out *ReviewOutput) outcome {
	explanation := fmt.Sprintf("I found %d consistency issue(s) in the brief.", len(out.Findings))
	if len(out.Findings) == 0 {
		explanation = "The brief looks consistent — no issues found."
	}
	return outcome{
		action:      actionBriefReviewed,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.BriefReview = out },
		event:       SSEEventCheckBriefComplete,
		payload:     CheckBriefCompleteEventPayload{Consistent: r.Consistent, FindingCount: len(out.Findings)},
		readOnly:    true,
	}
}

// postsReviewOutcome reports the posts' review as the tool returned it:
// the open findings, the dismissed ones left out.
func postsReviewOutcome(r *consistency.PostsReview, out *ReviewOutput) outcome {
	explanation := fmt.Sprintf("%d of %d checked post(s) drift from the brief.", len(out.Findings), r.Checked)
	if len(out.Findings) == 0 {
		explanation = fmt.Sprintf("Checked %d post(s); they all follow the brief.", r.Checked)
	}
	return outcome{
		action:      actionPostsReviewed,
		explanation: explanation,
		attach:      func(resp *CampaignAssistantResponse) { resp.PostsReview = out },
		event:       SSEEventCheckPostsComplete,
		payload:     CheckPostsCompleteEventPayload{Checked: r.Checked, Total: r.Total, Capped: r.Capped, DriftCount: len(out.Findings)},
		readOnly:    true,
	}
}
