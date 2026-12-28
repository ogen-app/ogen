package adapt

import (
	"context"
	"fmt"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/scheduling"
	"github.com/ogen-app/ogen/src/usecase/settings"
)

// plan dates each job by schedule. A copy of an undated original has no
// date, whatever the schedule.
func (s *Service) plan(ctx context.Context, original *models.Post, jobs []job, schedule string) error {
	if original.ScheduledAt == nil || schedule == ScheduleUnscheduled {
		return nil
	}
	if schedule == ScheduleSameTime {
		for i := range jobs {
			jobs[i].at = new(*original.ScheduledAt)
		}
		return nil
	}
	campaign := new(models.Campaign)
	if err := s.db.NewSelect().Model(campaign).Where("c.id = ?", original.CampaignID).Scan(ctx); err != nil {
		return fmt.Errorf("read the campaign's schedule: %w", err)
	}
	loc, err := settings.ResolveTimezone(campaign.Timezone)
	if err != nil {
		loc = time.UTC
	}
	spread(original, campaign, loc, s.now(), jobs)
	return nil
}

// spread puts the k-th platform of jobs, in request order, on the k-th
// enabled publishing day after the anchor, the later of the original's day
// and today in loc, at the campaign's time nudged by its spread. Two
// accounts on one platform share a day. A day past the campaign's end leaves
// the copy without a date.
func spread(original *models.Post, campaign *models.Campaign, loc *time.Location, now time.Time, jobs []job) {
	anchor := original.ScheduledAt.In(loc)
	if today := now.In(loc); dayOf(today).After(dayOf(anchor)) {
		anchor = today
	}
	enabled := scheduling.EnabledWeekdays(campaign.PublishingDays)
	order := map[string]int{}
	for i := range jobs {
		k, ok := order[jobs[i].target.PlatformID]
		if !ok {
			k = len(order) + 1
			order[jobs[i].target.PlatformID] = k
		}
		day := scheduling.NthPublishingDayAfter(dayOf(anchor), k, enabled)
		if campaign.EndDate != nil && day.After(dayOf(*campaign.EndDate)) {
			continue
		}
		jobs[i].at, _, _ = scheduling.ComposeScheduledAt(day.Format(time.DateOnly), original.ID+jobs[i].target.key(), loc,
			campaign.PublishingTime, campaign.PublishingDays, campaign.SpreadMinutes, nil, nil)
	}
}

// dayOf is t's calendar day, as a UTC midnight.
func dayOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
