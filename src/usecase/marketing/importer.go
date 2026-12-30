package marketing

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// MaxImportBytes bounds a CSV import.
const MaxImportBytes = 10 << 20

// Import errors. Each is the caller's to fix, never worth a retry.
var (
	ErrImportTooLarge = errors.New("marketing: the CSV is larger than 10 MB")
	ErrImportCSV      = errors.New("marketing: the file isn't a readable CSV with a header row")
	ErrImportMapping  = errors.New("marketing: the column mapping doesn't fit the CSV")
	ErrImportConsent  = errors.New("marketing: an import needs a consent method and statement")
	ErrImportList     = errors.New("marketing: contacts can only be added to one static list")
	ErrImportConfirm  = errors.New("marketing: confirmation emails can't be sent from here; skip confirmation")
)

// ContactConfirmEnqueuer queues an imported contact's confirmation email
// inside the import's transaction. *queues.Enqueuer implements it.
type ContactConfirmEnqueuer interface {
	EnqueueContactConfirmTx(ctx context.Context, tx *sql.Tx, contactID, toEmail, toName string) error
}

// Importer turns CSV files into contacts. Imports are stateless: each step
// reads the file again.
type Importer struct {
	db        *bun.DB
	topics    repository.EmailTopicRepository
	contacts  repository.EmailContactRepository
	supp      repository.EmailSuppressionRepository
	audiences repository.EmailAudienceRepository
	confirms  ContactConfirmEnqueuer
	now       func() time.Time
}

// NewImporter builds the importer. With a nil confirms every commit must
// skip confirmation.
func NewImporter(db *bun.DB, topics repository.EmailTopicRepository, contacts repository.EmailContactRepository, supp repository.EmailSuppressionRepository, audiences repository.EmailAudienceRepository, confirms ContactConfirmEnqueuer) *Importer {
	return &Importer{db: db, topics: topics, contacts: contacts, supp: supp, audiences: audiences, confirms: confirms, now: func() time.Time { return time.Now().UTC() }}
}

// Mapping says which 0-based columns hold the address and the name; Name is
// -1 for none.
type Mapping struct {
	Email int
	Name  int
}

// Prepared is what a CSV looks like before mapping.
type Prepared struct {
	Headers   []string
	RowCount  int
	Sample    [][]string
	Suggested Mapping
}

// sampleRows is how many data rows Prepare shows.
const sampleRows = 5

// Prepare reads a CSV's header, row count and first rows, and guesses which
// columns hold the address and the name.
func (im *Importer) Prepare(data []byte) (*Prepared, error) {
	headers, rows, err := parseCSV(data)
	if err != nil {
		return nil, err
	}
	return &Prepared{Headers: headers, RowCount: len(rows), Sample: rows[:min(sampleRows, len(rows))], Suggested: suggestMapping(headers)}, nil
}

// Problem is a row an import skips. Row is 1-based, counting the header.
type Problem struct {
	Row    int
	Value  string
	Reason string
}

// Problem reasons.
const (
	ProblemMissingEmail = "missing_email"
	ProblemInvalidEmail = "invalid_email"
	ProblemDuplicate    = "duplicate"
)

// maxProblems bounds the skipped rows a review lists.
const maxProblems = 20

// Review is what an import would do: create new contacts, add existing ones
// to the list, skip suppressed new addresses and invalid rows.
type Review struct {
	New        int
	Existing   int
	Suppressed int
	Invalid    int
	Problems   []Problem
}

// plan is an import sorted by what happens to each address.
type plan struct {
	newContacts []repository.ImportedContact
	existing    map[string]string
	suppressed  int
	invalid     int
	problems    []Problem
}

// Review dry-runs an import.
func (im *Importer) Review(ctx context.Context, data []byte, m Mapping) (*Review, error) {
	p, err := im.plan(ctx, data, m)
	if err != nil {
		return nil, err
	}
	return &Review{New: len(p.newContacts), Existing: len(p.existing), Suppressed: p.suppressed, Invalid: p.invalid, Problems: p.problems}, nil
}

// Commit is an import to write. ListID names an existing static list, or
// NewListName a list by name: the static list already called that, or a new
// one. Both empty adds to no list.
type Commit struct {
	CSV              []byte
	Mapping          Mapping
	ConsentMethod    string
	ConsentStatement string
	Topics           []string
	ListID           string
	NewListName      string
	SkipConfirmation bool
	Actor            string
}

// Committed is what an import did.
type Committed struct {
	Created           int
	Existing          int
	Suppressed        int
	Invalid           int
	ConfirmationsSent int
	ListID            string
}

// Commit writes an import in one transaction: the new contacts with their
// consent and topics, the topics for existing contacts who haven't chosen
// them, the list, and a confirmation email per new contact unless skipped.
// New contacts stay pending until they confirm; with SkipConfirmation they
// are confirmed at once. Repeating a commit is safe: contacts made the first
// time count as existing, get no second confirmation, and land in the same
// list.
func (im *Importer) Commit(ctx context.Context, in Commit) (*Committed, error) {
	consent := models.EmailConsent{Method: strings.TrimSpace(in.ConsentMethod), Statement: strings.TrimSpace(in.ConsentStatement), By: in.Actor}
	if consent.Method == "" || consent.Statement == "" {
		return nil, ErrImportConsent
	}
	if !in.SkipConfirmation && im.confirms == nil {
		return nil, ErrImportConfirm
	}
	if err := im.checkTopics(ctx, in.Topics); err != nil {
		return nil, err
	}
	if err := im.checkList(ctx, in.ListID, in.NewListName); err != nil {
		return nil, err
	}
	p, err := im.plan(ctx, in.CSV, in.Mapping)
	if err != nil {
		return nil, err
	}

	at := im.now()
	consent.At = at
	topics := make(map[string]models.TopicChoice, len(in.Topics))
	for _, key := range in.Topics {
		topics[key] = models.TopicChoice{On: true, Source: models.TopicChoiceImport, At: at, By: in.Actor}
	}
	var confirmedAt *time.Time
	if in.SkipConfirmation {
		confirmedAt = &at
	}
	out := &Committed{Existing: len(p.existing), Suppressed: p.suppressed, Invalid: p.invalid, ListID: in.ListID}
	err = im.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		created, err := im.contacts.InsertImported(ctx, tx, p.newContacts, consent, confirmedAt, topics)
		if err != nil {
			return err
		}
		out.Created = len(created)
		raced, err := im.racedContacts(ctx, tx, p.newContacts, created)
		if err != nil {
			return err
		}
		out.Existing += len(raced)
		existingIDs := slices.Concat(slices.Collect(maps.Values(p.existing)), raced)
		if err := im.contacts.FillTopics(ctx, tx, existingIDs, topics); err != nil {
			return err
		}
		if err := im.addToList(ctx, tx, in, out, created, existingIDs); err != nil {
			return err
		}
		if in.SkipConfirmation {
			return nil
		}
		for _, c := range p.newContacts {
			id, ok := created[repository.NormalizeEmail(c.Email)]
			if !ok {
				continue
			}
			if err := im.confirms.EnqueueContactConfirmTx(ctx, tx.Tx, id, c.Email, c.Name); err != nil {
				return err
			}
			out.ConfirmationsSent++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// racedContacts returns the ids of new addresses that became contacts
// between the plan and the insert, a signup or another import, so they are
// treated as existing ones.
func (im *Importer) racedContacts(ctx context.Context, tx bun.Tx, newContacts []repository.ImportedContact, created map[string]string) ([]string, error) {
	var missed []string
	for _, c := range newContacts {
		if _, ok := created[c.Email]; !ok {
			missed = append(missed, c.Email)
		}
	}
	if len(missed) == 0 {
		return nil, nil
	}
	found, err := im.contacts.ExistingByEmail(ctx, tx, missed)
	if err != nil {
		return nil, err
	}
	return slices.Collect(maps.Values(found)), nil
}

// addToList adds every imported and existing contact to the list the commit
// names, finding or creating it by name for NewListName.
func (im *Importer) addToList(ctx context.Context, tx bun.Tx, in Commit, out *Committed, created map[string]string, existingIDs []string) error {
	if name := strings.TrimSpace(in.NewListName); name != "" {
		id, err := im.listNamed(ctx, tx, name, in.Actor)
		if err != nil {
			return err
		}
		out.ListID = id
	}
	if out.ListID == "" {
		return nil
	}
	ids := slices.Clone(existingIDs)
	for _, id := range created {
		ids = append(ids, id)
	}
	_, err := im.audiences.AddMembers(ctx, tx, out.ListID, ids, in.Actor)
	return err
}

// listNamed returns the static list called name (ignoring case), creating it
// when there is none, so a repeated commit fills the list the first one made.
// The name's lock makes overlapping commits find the same list.
func (im *Importer) listNamed(ctx context.Context, tx bun.Tx, name, actor string) (string, error) {
	if err := im.audiences.LockListName(ctx, tx, name); err != nil {
		return "", err
	}
	a, err := im.audiences.StaticByName(ctx, tx, name)
	if err == nil {
		return a.ID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id, err := models.NewID()
	if err != nil {
		return "", err
	}
	return id, im.audiences.Create(ctx, tx, &models.EmailAudience{ID: id, Name: name, Kind: models.AudienceList, CreatedBy: actor})
}

func (im *Importer) checkTopics(ctx context.Context, keys []string) error {
	for _, key := range keys {
		t, err := im.topics.Get(ctx, key)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !t.Active()) {
			return fmt.Errorf("%w: %q", ErrUnknownTopic, key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkList allows one target: an existing static list or a new one.
func (im *Importer) checkList(ctx context.Context, listID, newName string) error {
	if listID == "" {
		return nil
	}
	if strings.TrimSpace(newName) != "" {
		return ErrImportList
	}
	a, err := im.audiences.Get(ctx, listID)
	if err != nil {
		return err
	}
	if !a.Static() {
		return ErrImportList
	}
	return nil
}

// plan reads the mapped columns and sorts each row: invalid or repeated,
// already a contact, a suppressed new address, or a new contact.
func (im *Importer) plan(ctx context.Context, data []byte, m Mapping) (*plan, error) {
	headers, rows, err := parseCSV(data)
	if err != nil {
		return nil, err
	}
	if m.Email < 0 || m.Email >= len(headers) || m.Name < -1 || m.Name >= len(headers) || m.Name == m.Email {
		return nil, ErrImportMapping
	}
	p := &plan{}
	skip := func(row int, value, reason string) {
		p.invalid++
		if len(p.problems) < maxProblems {
			p.problems = append(p.problems, Problem{Row: row, Value: value, Reason: reason})
		}
	}
	seen := map[string]bool{}
	var valid []repository.ImportedContact
	for i, row := range rows {
		raw := strings.TrimSpace(cell(row, m.Email))
		addr := repository.NormalizeEmail(raw)
		switch {
		case addr == "":
			skip(i+2, raw, ProblemMissingEmail)
		case !validAddress(addr):
			skip(i+2, raw, ProblemInvalidEmail)
		case seen[addr]:
			skip(i+2, raw, ProblemDuplicate)
		default:
			seen[addr] = true
			valid = append(valid, repository.ImportedContact{Email: addr, Name: strings.TrimSpace(cell(row, m.Name))})
		}
	}
	return p, im.sort(ctx, p, valid)
}

// sort splits valid addresses into existing contacts, suppressed new
// addresses and new contacts.
func (im *Importer) sort(ctx context.Context, p *plan, valid []repository.ImportedContact) error {
	addrs := make([]string, len(valid))
	for i, c := range valid {
		addrs[i] = c.Email
	}
	existing, err := im.contacts.ExistingByEmail(ctx, im.db, addrs)
	if err != nil {
		return err
	}
	suppressed, err := im.supp.Suppressed(ctx, addrs)
	if err != nil {
		return err
	}
	p.existing = existing
	for _, c := range valid {
		switch {
		case existing[c.Email] != "":
		case suppressed[c.Email]:
			p.suppressed++
		default:
			p.newContacts = append(p.newContacts, c)
		}
	}
	return nil
}

// parseCSV reads an RFC 4180 file: a header row, then data rows. Rows may
// have fewer or more cells than the header; blank lines are skipped.
func parseCSV(data []byte) ([]string, [][]string, error) {
	if len(data) > MaxImportBytes {
		return nil, nil, ErrImportTooLarge
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	headers, err := r.Read()
	if err != nil {
		return nil, nil, ErrImportCSV
	}
	for i := range headers {
		headers[i] = strings.TrimSpace(headers[i])
	}
	var rows [][]string
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", ErrImportCSV, err)
		}
		rows = append(rows, row)
	}
	return headers, rows, nil
}

func cell(row []string, col int) string {
	if col < 0 || col >= len(row) {
		return ""
	}
	return row[col]
}

// validAddress accepts a bare address with a dotted domain.
func validAddress(addr string) bool {
	a, err := mail.ParseAddress(addr)
	if err != nil || a.Address != addr {
		return false
	}
	_, domain, ok := strings.Cut(addr, "@")
	return ok && strings.Contains(domain, ".") && !strings.HasSuffix(domain, ".")
}

// suggestMapping guesses the address and name columns from the headers.
func suggestMapping(headers []string) Mapping {
	m := Mapping{Email: -1, Name: -1}
	for i, h := range headers {
		h = strings.ToLower(h)
		switch {
		case m.Email < 0 && (strings.Contains(h, "email") || strings.Contains(h, "e-mail") || h == "mail"):
			m.Email = i
		case m.Name < 0 && (h == "name" || strings.Contains(h, "full name") || h == "first name" || h == "contact"):
			m.Name = i
		}
	}
	return m
}
