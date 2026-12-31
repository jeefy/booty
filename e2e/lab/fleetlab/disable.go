package fleetlab

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// CleanupJob is the flightctl chart's post-delete hook Job (chart 1.4.1,
// templates/flightctl-cleanup-job.yaml). Argo CD runs it when it deletes
// the Application, and its delete policy removes it once it succeeds, so
// the suite finds it by its events.
const CleanupJob = "flightctl-cleanup"

// JobCompleted reads `kubectl get events -o json` and reports whether Job
// name has a Completed event newer than since. It also returns the reasons
// of the Job's newer events, oldest first. An event's time is the latest of
// its creation, lastTimestamp, eventTime and series.lastObservedTime.
func JobCompleted(raw []byte, name string, since time.Time) (bool, []string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				CreationTimestamp time.Time `json:"creationTimestamp"`
			} `json:"metadata"`
			InvolvedObject struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"involvedObject"`
			Reason        string    `json:"reason"`
			LastTimestamp time.Time `json:"lastTimestamp"`
			EventTime     time.Time `json:"eventTime"`
			Series        *struct {
				LastObservedTime time.Time `json:"lastObservedTime"`
			} `json:"series"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return false, nil, fmt.Errorf("events: %w", err)
	}
	type event struct {
		at     time.Time
		reason string
	}
	var evs []event
	for _, it := range list.Items {
		if it.InvolvedObject.Kind != "Job" || it.InvolvedObject.Name != name {
			continue
		}
		at := it.Metadata.CreationTimestamp
		ts := []time.Time{it.LastTimestamp, it.EventTime}
		if it.Series != nil {
			ts = append(ts, it.Series.LastObservedTime)
		}
		for _, t := range ts {
			if t.After(at) {
				at = t
			}
		}
		if at.Before(since) {
			continue
		}
		evs = append(evs, event{at, it.Reason})
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].at.Before(evs[j].at) })
	done := false
	reasons := []string{}
	for _, e := range evs {
		reasons = append(reasons, e.reason)
		done = done || e.reason == "Completed"
	}
	return done, reasons, nil
}
