package signup_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

type enrolled struct{ trigger, user, tenant string }

type fakeEnroller struct{ got []enrolled }

func (f *fakeEnroller) EnrolTx(_ context.Context, tx *sql.Tx, trigger models.JourneyTrigger, userID, tenantID string) error {
	if tx == nil {
		return sql.ErrTxDone
	}
	f.got = append(f.got, enrolled{string(trigger), userID, tenantID})
	return nil
}

// TestSignupEnrolsTheOwnerInJourneys checks a signup enrols its owner in the
// workspace_created journeys, inside the signup transaction.
func TestSignupEnrolsTheOwnerInJourneys(t *testing.T) {
	f := newInviteFixture(t)
	j := &fakeEnroller{}
	f.signup.SetJourneys(j)
	res, err := f.signup.Create(t.Context(), input("ann@acme.com", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(j.got) != 1 || j.got[0] != (enrolled{string(models.JourneyWorkspaceCreated), res.User.ID, res.Tenant.ID}) {
		t.Fatalf("enrolled = %+v", j.got)
	}
}
