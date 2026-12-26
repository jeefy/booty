package zfslab

import "github.com/jeefy/booty/e2e/lab/labtest"

// AlertPresent reports whether an alert named name whose labels include
// every pair in labels is active in any state (pending or firing).
func AlertPresent(alerts []labtest.PromAlert, name string, labels map[string]string) bool {
	return findAlert(alerts, name, labels, "")
}

// FiringAlert reports whether such an alert is firing.
func FiringAlert(alerts []labtest.PromAlert, name string, labels map[string]string) bool {
	return findAlert(alerts, name, labels, "firing")
}

func findAlert(alerts []labtest.PromAlert, name string, labels map[string]string, state string) bool {
next:
	for _, a := range alerts {
		if a.Name != name || (state != "" && a.State != state) {
			continue
		}
		for k, v := range labels {
			if a.Labels[k] != v {
				continue next
			}
		}
		return true
	}
	return false
}
