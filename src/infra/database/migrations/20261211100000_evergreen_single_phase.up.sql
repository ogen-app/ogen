-- Evergreen content has no arc to move through, so the evergreen system type
-- gets one continuous phase instead of the three staged ones it was seeded
-- with (Foundation → Distribute & Cross-Link → Refresh & Compound). The
-- campaign's whole date range becomes one window and every post is written
-- for the same steady purpose. One phase, not none: content_plan and the
-- campaign assistant need a phase to plan and write against.
--
-- Foundation (Kj) stays as the one phase, so posts already on it keep it.
-- Posts on the other two move onto it first (posts.campaign_type_phase_id has
-- no ON DELETE). Every evergreen phase plan is dropped, so those campaigns
-- go back to the derived plan: one window over the campaign's dates.
UPDATE posts
SET campaign_type_phase_id = 'Kj'
WHERE campaign_type_phase_id IN ('hD', 'IO');

DELETE FROM campaign_phase_windows
WHERE phase_id IN ('Kj', 'hD', 'IO');

DELETE FROM campaigns_types_phases
WHERE id IN ('hD', 'IO');

UPDATE campaigns_types_phases
SET name = 'Always on',
    purpose = 'Publish lasting, useful content at a steady pace, every post written for the same purpose: '
        || 'to stay true and worth finding months and years from now. '
        || 'How-to and tutorial posts with stable steps, explainers and definitions ("what is X"), '
        || 'reference pieces (comparisons, checklists, decision frameworks), originals worth citing '
        || '(research summaries, lessons learned), and fresh angles or formats on the brand''s core topics. '
        || 'Lead with what the reader is looking for. Leave out dates, prices, trends, news hooks and '
        || 'time-limited offers that would date the post.',
    sequence = 1,
    updated_at = now()
WHERE id = 'Kj';
