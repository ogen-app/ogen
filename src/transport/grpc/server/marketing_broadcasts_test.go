package server

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// TestNotSentCountsWhoTheDispatchLeftOut adds the contacts the audience left
// out when the send started, which have no email log, to the emails skipped
// at send time.
func TestNotSentCountsWhoTheDispatchLeftOut(t *testing.T) {
	f := repository.BroadcastFunnel{TopicOff: 1, Suppressed: 2, Stopped: 3, Failed: 4}
	got := notSentProto(f, &models.BroadcastReach{Total: 100, Reachable: 80, Suppressed: 15, Unconfirmed: 3, TopicOff: 2})
	if got.GetSuppressed() != 17 || got.GetUnconfirmed() != 3 || got.GetTopicOff() != 3 || got.GetStopped() != 3 || got.GetFailed() != 4 {
		t.Errorf("not sent = %v", got)
	}
	if bare := notSentProto(f, nil); bare.GetSuppressed() != 2 || bare.GetTopicOff() != 1 {
		t.Errorf("with no reach recorded = %v", bare)
	}
}
