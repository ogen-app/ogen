package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ErrJourneyVersionConflict is a save whose base version is no longer the
// journey's current one, or a save to an archived journey.
var ErrJourneyVersionConflict = errors.New("journey changed since the edit started")

// ErrJourneyKeyTaken is a create whose key another journey has.
var ErrJourneyKeyTaken = errors.New("journey key taken")

// journeyKeyUnique is the unique constraint on email_journeys.key.
const journeyKeyUnique = "email_journeys_key_key"

// JourneyStats counts what a journey, or one of its steps, has done.
type JourneyStats struct {
	Waiting int `bun:"waiting"`
	Sent    int `bun:"sent"`
	Skipped int `bun:"skipped"`
	Left    int `bun:"left_"`
	Failed  int `bun:"failed"`
	Opened  int `bun:"opened"`
	Clicked int `bun:"clicked"`
}

func (s *JourneyStats) add(o JourneyStats) {
	s.Waiting += o.Waiting
	s.Sent += o.Sent
	s.Skipped += o.Skipped
	s.Left += o.Left
	s.Failed += o.Failed
	s.Opened += o.Opened
	s.Clicked += o.Clicked
}

// JourneyStepStats is one step's numbers, keyed by step uid.
type JourneyStepStats map[string]JourneyStats

// JourneyPerson is one person in a journey at their latest step.
type JourneyPerson struct {
	UserID      string    `bun:"user_id"`
	Email       string    `bun:"email"`
	Name        string    `bun:"name"`
	TenantID    string    `bun:"tenant_id"`
	TenantName  string    `bun:"tenant_name"`
	State       string    `bun:"state"`
	StepUID     string    `bun:"step_uid"`
	TemplateKey string    `bun:"template_key"`
	At          time.Time `bun:"at"`
}

// The states a person can be in, at their latest step.
const (
	JourneyStateWaiting = "waiting"
	JourneyStateSent    = "sent"
	JourneyStateSkipped = "skipped"
	JourneyStateLeft    = "left"
	JourneyStateFailed  = "failed"
)

// JourneyPeopleQuery pages through a journey's people, latest step first.
type JourneyPeopleQuery struct {
	JourneyID string
	// State keeps people in one state; empty keeps everyone.
	State        string
	Limit        int
	CursorAt     time.Time
	CursorUserID string
}

// EmailJourneyRepository stores journeys and reads their numbers. Journeys
// are global, not tenant-scoped.
type EmailJourneyRepository interface {
	// List returns journeys newest first, archived ones only when asked.
	List(ctx context.Context, includeArchived bool) ([]models.EmailJourney, error)
	// Get returns one journey; sql.ErrNoRows when unknown.
	Get(ctx context.Context, id string) (*models.EmailJourney, error)
	// Running returns the live and paused journeys a trigger enrols in.
	Running(ctx context.Context, trigger models.JourneyTrigger) ([]models.EmailJourney, error)
	// Create inserts a journey.
	Create(ctx context.Context, j *models.EmailJourney) error
	// SaveVersion appends v as the next version and makes it current. A
	// non-empty name renames the journey and a non-nil description replaces
	// its description. v.Version is set from the journey. A non-nil base
	// must be the current version (0 before the first save), and the
	// journey must not be archived, or ErrJourneyVersionConflict;
	// sql.ErrNoRows when unknown.
	SaveVersion(ctx context.Context, id string, base *int, v models.JourneyVersion, name string, description *string) (*models.EmailJourney, error)
	// SetStatus moves the journey from status from to status to; sql.ErrNoRows
	// when it is unknown or no longer in from.
	SetStatus(ctx context.Context, id string, from, to models.JourneyStatus) (*models.EmailJourney, error)
	// Stats returns each journey's step numbers, by journey id.
	Stats(ctx context.Context, journeyIDs []string) (map[string]JourneyStepStats, error)
	// People pages through a journey's people.
	People(ctx context.Context, q JourneyPeopleQuery) ([]JourneyPerson, error)
}

type emailJourneyRepository struct {
	db *bun.DB
}

// NewEmailJourneyRepository returns a Bun-backed EmailJourneyRepository.
func NewEmailJourneyRepository(db *bun.DB) EmailJourneyRepository {
	return &emailJourneyRepository{db: db}
}

func (r *emailJourneyRepository) List(ctx context.Context, includeArchived bool) ([]models.EmailJourney, error) {
	var out []models.EmailJourney
	q := r.db.NewSelect().Model(&out).OrderExpr("ej.created_at DESC, ej.id DESC")
	if !includeArchived {
		q = q.Where("ej.status <> ?", models.JourneyArchived)
	}
	return out, q.Scan(ctx)
}

func (r *emailJourneyRepository) Get(ctx context.Context, id string) (*models.EmailJourney, error) {
	j := new(models.EmailJourney)
	if err := r.db.NewSelect().Model(j).Where("ej.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return j, nil
}

func (r *emailJourneyRepository) Running(ctx context.Context, trigger models.JourneyTrigger) ([]models.EmailJourney, error) {
	var out []models.EmailJourney
	err := r.db.NewSelect().Model(&out).
		Where("ej.trigger = ?", trigger).
		Where("ej.status IN (?)", bun.List([]models.JourneyStatus{models.JourneyLive, models.JourneyPaused})).
		OrderExpr("ej.created_at, ej.id").
		Scan(ctx)
	return out, err
}

func (r *emailJourneyRepository) Create(ctx context.Context, j *models.EmailJourney) error {
	if j.Versions == nil {
		j.Versions = []models.JourneyVersion{}
	}
	_, err := r.db.NewInsert().Model(j).Returning("created_at, updated_at").Exec(ctx)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" && pgErr.ConstraintName == journeyKeyUnique {
		return ErrJourneyKeyTaken
	}
	return err
}

func (r *emailJourneyRepository) SaveVersion(ctx context.Context, id string, base *int, v models.JourneyVersion, name string, description *string) (*models.EmailJourney, error) {
	j := new(models.EmailJourney)
	q := r.db.NewUpdate().Model(j).
		Set("versions = ej.versions || jsonb_build_array(jsonb_set(?::jsonb, '{version}', to_jsonb(ej.current_version + 1)))", v).
		Set("current_version = ej.current_version + 1").
		Set("name = COALESCE(NULLIF(?, ''), ej.name)", name).
		Set("updated_at = clock_timestamp()").
		Where("ej.id = ?", id).
		Where("ej.status <> ?", models.JourneyArchived)
	if description != nil {
		q = q.Set("description = ?", *description)
	}
	if base != nil {
		q = q.Where("ej.current_version = ?", *base)
	}
	err := q.Returning("*").Scan(ctx)
	if !errors.Is(err, sql.ErrNoRows) {
		return j, err
	}
	if _, err := r.Get(ctx, id); err != nil {
		return nil, err
	}
	return nil, ErrJourneyVersionConflict
}

func (r *emailJourneyRepository) SetStatus(ctx context.Context, id string, from, to models.JourneyStatus) (*models.EmailJourney, error) {
	j := new(models.EmailJourney)
	err := r.db.NewUpdate().Model(j).
		Set("status = ?", to).
		Set("updated_at = clock_timestamp()").
		Where("ej.id = ?", id).
		Where("ej.status = ?", from).
		Returning("*").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return j, nil
}

// journeyStepPrefix matches the outbox dedupe keys of a journey's steps.
func journeyStepPrefix(journeyID string) string {
	return "journey:" + escapeLike(journeyID) + ":%"
}

// waitingStepsSQL is the journey steps scheduled in the outbox whose email
// isn't logged yet: people waiting for their next step.
const waitingStepsSQL = `job_outbox o WHERE o.dedupe_key LIKE 'journey:%' AND o.dedupe_key LIKE ANY (?)
	AND NOT EXISTS (SELECT 1 FROM email_logs l WHERE l.idempotency_key = o.dedupe_key)`

// The journey email log statuses each number counts.
const (
	sentStatusesSQL = `('sent', 'delivered', 'opened', 'clicked', 'bounced', 'complained')`
	leftStatusesSQL = `('left', 'skipped_journey_off')`
)

func (r *emailJourneyRepository) Stats(ctx context.Context, journeyIDs []string) (map[string]JourneyStepStats, error) {
	out := map[string]JourneyStepStats{}
	if len(journeyIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		JourneyID string `bun:"journey_id"`
		Step      string `bun:"step"`
		JourneyStats
	}
	err := r.db.NewRaw(`
		SELECT l.journey_id, l.journey_step AS step, 0 AS waiting,
		       count(*) FILTER (WHERE l.status IN `+sentStatusesSQL+`) AS sent,
		       count(*) FILTER (WHERE l.status LIKE 'skipped%' AND l.status NOT IN `+leftStatusesSQL+`) AS skipped,
		       count(*) FILTER (WHERE l.status IN `+leftStatusesSQL+`) AS left_,
		       count(*) FILTER (WHERE l.status = 'failed') AS failed,
		       count(*) FILTER (WHERE l.first_opened_at IS NOT NULL) AS opened,
		       count(*) FILTER (WHERE l.clicks_count > 0) AS clicked
		  FROM email_logs l
		 WHERE l.journey_id IN (?)
		 GROUP BY 1, 2
		UNION ALL
		SELECT o.payload->'sendEmail'->>'journeyId', o.payload->'sendEmail'->>'journeyStep', count(*), 0, 0, 0, 0, 0, 0
		  FROM `+waitingStepsSQL+`
		 GROUP BY 1, 2`,
		bun.List(journeyIDs), pgdialect.Array(prefixes(journeyIDs))).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		steps := out[row.JourneyID]
		if steps == nil {
			steps = JourneyStepStats{}
			out[row.JourneyID] = steps
		}
		s := steps[row.Step]
		s.add(row.JourneyStats)
		steps[row.Step] = s
	}
	return out, nil
}

func prefixes(journeyIDs []string) []string {
	out := make([]string, len(journeyIDs))
	for i, id := range journeyIDs {
		out[i] = journeyStepPrefix(id)
	}
	return out
}

// Total adds up the steps' numbers.
func (s JourneyStepStats) Total() JourneyStats {
	var t JourneyStats
	for _, st := range s {
		t.add(st)
	}
	return t
}

func (r *emailJourneyRepository) People(ctx context.Context, q JourneyPeopleQuery) ([]JourneyPerson, error) {
	var out []JourneyPerson
	err := r.db.NewRaw(`
		WITH ev AS (
			SELECT o.payload->'sendEmail'->>'userId' AS user_id, o.payload->'sendEmail'->>'tenantId' AS tenant_id,
			       'waiting' AS state, o.payload->'sendEmail'->>'journeyStep' AS step_uid,
			       o.payload->'sendEmail'->>'templateKey' AS template_key,
			       COALESCE((o.payload->>'scheduledAt')::timestamptz, o.created_at) AS at, 1 AS waiting
			  FROM `+waitingStepsSQL+`
			UNION ALL
			SELECT l.user_id, l.tenant_id,
			       CASE WHEN l.status IN `+sentStatusesSQL+` THEN 'sent'
			            WHEN l.status IN `+leftStatusesSQL+` THEN 'left'
			            WHEN l.status = 'failed' THEN 'failed'
			            ELSE 'skipped' END,
			       l.journey_step, l.template_id, l.created_at, 0
			  FROM email_logs l
			 WHERE l.journey_id = ? AND l.user_id IS NOT NULL
		), latest AS (
			SELECT DISTINCT ON (user_id) * FROM ev ORDER BY user_id, waiting DESC, at DESC
		)
		SELECT p.user_id, COALESCE(u.email, '') AS email, COALESCE(u.name, '') AS name,
		       COALESCE(p.tenant_id, '') AS tenant_id, COALESCE(tn.name, '') AS tenant_name,
		       p.state, COALESCE(p.step_uid, '') AS step_uid, COALESCE(p.template_key, '') AS template_key, p.at
		  FROM latest p
		  LEFT JOIN users u ON u.id = p.user_id
		  LEFT JOIN tenants tn ON tn.id = p.tenant_id
		 WHERE (? = '' OR p.state = ?)
		   AND (?::timestamptz IS NULL OR (p.at, p.user_id) < (?::timestamptz, ?))
		 ORDER BY p.at DESC, p.user_id DESC
		 LIMIT ?`,
		pgdialect.Array([]string{journeyStepPrefix(q.JourneyID)}), q.JourneyID,
		q.State, q.State,
		nullTime(q.CursorAt), nullTime(q.CursorAt), q.CursorUserID,
		q.Limit).Scan(ctx, &out)
	return out, err
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
