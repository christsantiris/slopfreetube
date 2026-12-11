package pipeline

import (
	"context"
	"testing"
	"time"

	"slopfreetube/internal/db"
)

func TestAuditStreamsPassingVideoWithoutWaitingForSlowWorkers(t *testing.T) {
	releaseSlow := make(chan struct{})
	defer close(releaseSlow)
	published := make(chan db.Video, 3)
	finished := make(chan MineResult, 1)
	go func() {
		videos, stats, _ := auditVideos(context.Background(), "test-model",
			[]db.Video{{ID: "fast"}, {ID: "slow"}, {ID: "slop"}}, 3,
			func(v db.Video) { published <- v },
			func(ctx context.Context, _ string, v db.Video) (SlopAuditVerdict, string, error) {
				if v.ID == "slow" {
					select {
					case <-releaseSlow:
					case <-ctx.Done():
						return SlopAuditVerdict{}, "", ctx.Err()
					}
				}
				return SlopAuditVerdict{IsOnTopic: true, IsAISlop: v.ID == "slop", AuthenticityScore: 95, OneLineReason: "Audit evidence"}, "test-model", nil
			})
		finished <- MineResult{Videos: videos, Stats: MineStats{AuditedCount: stats.AuditedCount, DroppedAISlop: stats.DroppedAISlop}}
	}()
	select {
	case video := <-published:
		if video.ID != "fast" || video.AuthenticityScore != 95 {
			t.Fatalf("expected the fast passing audit first: %+v", video)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("passing video was held until the whole batch completed")
	}
	select {
	case <-finished:
		t.Fatal("batch should still be waiting for the slow audit")
	default:
	}
	// Release without closing so the deferred close remains valid on early failures.
	releaseSlow <- struct{}{}
	select {
	case result := <-finished:
		if len(result.Videos) != 2 || result.Videos[0].ID != "fast" || result.Videos[1].ID != "slow" || result.Stats.DroppedAISlop != 1 {
			t.Fatalf("unexpected completed batch: %+v", result)
		}
		if len(published) != 1 || (<-published).ID != "slow" {
			t.Fatal("only passing audits may be published")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("audit workers failed to finish")
	}
}
