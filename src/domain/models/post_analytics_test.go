package models_test

import (
	"math"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestEngagementRate(t *testing.T) {
	cases := []struct {
		name                           string
		likes, comments, shares, reach int
		want                           float64
	}{
		{"a normal post", 30, 2, 1, 1817, 33.0 / 1817},
		{"no reach", 30, 2, 1, 0, 0},
		{"negative reach", 1, 0, 0, -5, 0},
		{"no interactions", 0, 0, 0, 500, 0},
		{"interactions above reach are not clamped", 40, 5, 5, 25, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := models.EngagementRate(tc.likes, tc.comments, tc.shares, tc.reach)
			if math.Abs(got-tc.want) > 1e-12 {
				t.Errorf("EngagementRate(%d, %d, %d, %d) = %v, want %v", tc.likes, tc.comments, tc.shares, tc.reach, got, tc.want)
			}
		})
	}
}
