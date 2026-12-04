package platform

import (
	"strings"
	"testing"
)

func TestValidateAddonValues(t *testing.T) {
	if err := ValidateAddons(DefaultAddonsConfig(ModeSolo)); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	bad := map[string]func(*AddonsConfig){
		"kured.startTime":       func(a *AddonsConfig) { a.Kured.StartTime = "8am" },
		"kured.endTime":         func(a *AddonsConfig) { a.Kured.EndTime = "24:00" },
		"kured.timeZone":        func(a *AddonsConfig) { a.Kured.TimeZone = "Mars/Olympus" },
		"kured.period":          func(a *AddonsConfig) { a.Kured.Period = "15" },
		"backups.dailyTTL":      func(a *AddonsConfig) { a.Backups.DailyTTL = "7d" },
		"backups.dailySchedule": func(a *AddonsConfig) { a.Backups.DailySchedule = "0 2 * *" },
		"descheduler.schedule":  func(a *AddonsConfig) { a.Descheduler.Schedule = "@every 5m" },
		"spegel.nodePort":       func(a *AddonsConfig) { a.Spegel.NodePort = 8080 },
		"spegel.hostPort":       func(a *AddonsConfig) { a.Spegel.HostPort = 70000 },
		"percentages":           func(a *AddonsConfig) { a.Descheduler.TargetPodThreshold = 150 },
	}
	for want, mutate := range bad {
		a := DefaultAddonsConfig(ModeSolo)
		mutate(&a)
		err := ValidateAddons(a)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	good := DefaultAddonsConfig(ModeSolo)
	good.Kured.TimeZone = "America/Detroit"
	good.Kured.StartTime = "9:30"
	good.Backups.DailySchedule = "@every 6h"
	good.Backups.WeeklySchedule = "@weekly"
	good.Descheduler.Schedule = "*/15 * * * MON-FRI"
	if err := ValidateAddons(good); err != nil {
		t.Fatalf("valid values rejected: %v", err)
	}
}
