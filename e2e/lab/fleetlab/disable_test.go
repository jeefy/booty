package fleetlab

import (
	"slices"
	"testing"
	"time"
)

func TestJobCompleted(t *testing.T) {
	raw := []byte(`{"kind":"List","items":[
	  {"metadata":{"creationTimestamp":"2026-12-25T09:00:00Z"},"involvedObject":{"kind":"Job","name":"flightctl-cleanup"},"reason":"Completed","lastTimestamp":"2026-12-25T09:00:00Z"},
	  {"metadata":{"creationTimestamp":"2026-12-25T10:01:00Z"},"involvedObject":{"kind":"Job","name":"flightctl-cleanup"},"reason":"SuccessfulCreate","lastTimestamp":"2026-12-25T10:01:00Z"},
	  {"metadata":{"creationTimestamp":"2026-12-25T10:01:30Z"},"involvedObject":{"kind":"Job","name":"flightctl-db-migration"},"reason":"Completed","lastTimestamp":"2026-12-25T10:01:30Z"},
	  {"metadata":{"creationTimestamp":"2026-12-25T10:01:40Z"},"involvedObject":{"kind":"Job","name":"flightctl-cleanup"},"reason":"Completed","lastTimestamp":null,"eventTime":"2026-12-25T10:01:40.123456Z"}]}`)
	since := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	done, reasons, err := JobCompleted(raw, CleanupJob, since)
	if err != nil || !done || !slices.Equal(reasons, []string{"SuccessfulCreate", "Completed"}) {
		t.Errorf("JobCompleted = %t %q %v, want true [SuccessfulCreate Completed]: the 09:00 event is from before the disable", done, reasons, err)
	}
	done, reasons, err = JobCompleted(raw, CleanupJob, since.Add(time.Hour))
	if err != nil || done || len(reasons) != 0 {
		t.Errorf("JobCompleted(later) = %t %q %v, want false and no events", done, reasons, err)
	}
	if _, _, err := JobCompleted([]byte("{"), CleanupJob, since); err == nil {
		t.Error("JobCompleted accepted broken JSON")
	}
}
