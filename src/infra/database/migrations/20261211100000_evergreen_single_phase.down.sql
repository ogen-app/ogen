-- Restores the three seeded evergreen phases. Posts moved onto Foundation and
-- the dropped phase plans stay as they are: which phase a post was on before
-- isn't recorded.
UPDATE campaigns_types_phases
SET name = 'Foundation',
    purpose = 'Build the cornerstone pieces the campaign will rely on for years. Pillar guides (definitive, comprehensive coverage of a topic), how-to and tutorial content (step-by-step with stable steps), explainers and definitions (glossaries, "what is X" pieces), reference content (comparisons, decision frameworks, checklists), and originals worth citing (research summaries, primary-source synthesis). Optimize for search intent that does not decay (informational, navigational, comparison).',
    sequence = 1,
    updated_at = now()
WHERE id = 'Kj';

INSERT INTO campaigns_types_phases (id, campaign_type_id, name, purpose, sequence) VALUES
('hD','uw','Distribute & Cross-Link','Spread the cornerstone reach across channels and weave it into the rest of the content graph. Channel-specific adaptations (long-form blog → carousel, threads, video, slide deck), internal cross-linking from newer pieces, syndication and republishing on partner channels, search-snippet optimization (FAQs, structured data, featured-snippet phrasing), and inclusion in onboarding / sales-enablement collateral so the asset earns reuse outside marketing.',2),
('IO','uw','Refresh & Compound','Keep evergreen content actually evergreen. Periodic updates (refresh statistics, swap dated examples, modernize screenshots, add new sections), audit and consolidation (merge overlapping pieces, redirect stale URLs), expansion based on what readers actually search for after landing (related-question content), and retirement of pieces that have aged past usefulness. Cadence: review every 6–12 months.',3)
ON CONFLICT (id) DO NOTHING;
