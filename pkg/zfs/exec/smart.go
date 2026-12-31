package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// smartctl exit-status bits 0 and 1 mean the command line or device open
// failed; higher bits report disk state and still come with valid JSON.
const smartctlFatalBits = 0x3

// SMARTAttribute is one ATA SMART attribute.
type SMARTAttribute struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Value      int    `json:"value"`
	Worst      int    `json:"worst"`
	Thresh     int    `json:"thresh"`
	WhenFailed string `json:"when_failed"`
	Raw        struct {
		Value  int64  `json:"value"`
		String string `json:"string"`
	} `json:"raw"`
}

type smartDoc struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
		Messages   []struct {
			String   string `json:"string"`
			Severity string `json:"severity"`
		} `json:"messages"`
	} `json:"smartctl"`
	Device struct {
		Name     string `json:"name"`
		InfoName string `json:"info_name"`
		Type     string `json:"type"`
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelFamily  string `json:"model_family"`
	ModelName    string `json:"model_name"`
	SerialNumber string `json:"serial_number"`
	Firmware     string `json:"firmware_version"`
	WWN          *struct {
		NAA int   `json:"naa"`
		OUI int64 `json:"oui"`
		ID  int64 `json:"id"`
	} `json:"wwn"`
	UserCapacity struct {
		Bytes int64 `json:"bytes"`
	} `json:"user_capacity"`
	RotationRate *int `json:"rotation_rate"`
	SmartStatus  *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current int `json:"current"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours int64 `json:"hours"`
	} `json:"power_on_time"`
	ATAAttributes *struct {
		Table []SMARTAttribute `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMeLog *struct {
		CriticalWarning  int   `json:"critical_warning"`
		PercentageUsed   int   `json:"percentage_used"`
		DataUnitsWritten int64 `json:"data_units_written"`
		MediaErrors      int64 `json:"media_errors"`
		AvailableSpare   int   `json:"available_spare"`
	} `json:"nvme_smart_health_information_log"`
}

// SMARTInfo is the subset of `smartctl -j -a` that Booty uses.
type SMARTInfo struct {
	Device   string
	Protocol string // ATA, NVMe, SCSI
	// Bus is nvme, sata, sas or unknown. smartctl cannot see USB bridges
	// reliably; the agent overrides this from sysfs.
	Bus           string
	ModelFamily   string
	Model         string
	Serial        string
	WWN           string
	Firmware      string
	CapacityBytes int64
	// RotationRate is RPM; 0 for SSDs, nil when unreported.
	RotationRate *int
	// Passed is the overall SMART verdict; nil when unknown.
	Passed       *bool
	TempC        *int
	PowerOnHours *int64
	// NVMe only.
	NVMeWearPct      *int
	NVMeWrittenBytes *int64
	NVMeMediaErrors  *int64
	// ATA only.
	Attributes []SMARTAttribute
	// SMR is true when the model is a known drive-managed SMR disk.
	SMR bool
	// ExitStatus is smartctl's exit bitmask (bits >= 2 report disk state).
	ExitStatus int
}

// Attr returns the ATA attribute with id.
func (s SMARTInfo) Attr(id int) (SMARTAttribute, bool) {
	for _, a := range s.Attributes {
		if a.ID == id {
			return a, true
		}
	}
	return SMARTAttribute{}, false
}

// ParseSmartctl parses `smartctl -j -a <dev>` output.
func ParseSmartctl(b []byte) (*SMARTInfo, error) {
	var d smartDoc
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("smartctl: %w", err)
	}
	if d.Smartctl.ExitStatus&smartctlFatalBits != 0 {
		msg := "device open or command failed"
		if len(d.Smartctl.Messages) > 0 {
			msg = d.Smartctl.Messages[0].String
		}
		return nil, fmt.Errorf("smartctl %s: exit status %d: %s", d.Device.Name, d.Smartctl.ExitStatus, msg)
	}
	s := &SMARTInfo{
		Device:        d.Device.Name,
		Protocol:      d.Device.Protocol,
		ModelFamily:   d.ModelFamily,
		Model:         d.ModelName,
		Serial:        d.SerialNumber,
		Firmware:      d.Firmware,
		CapacityBytes: d.UserCapacity.Bytes,
		RotationRate:  d.RotationRate,
		ExitStatus:    d.Smartctl.ExitStatus,
	}
	switch strings.ToLower(d.Device.Protocol) {
	case "nvme":
		s.Bus = "nvme"
	case "ata":
		s.Bus = "sata"
	case "scsi":
		s.Bus = "sas"
	default:
		s.Bus = "unknown"
	}
	if d.WWN != nil {
		s.WWN = fmt.Sprintf("0x%x%06x%09x", d.WWN.NAA, d.WWN.OUI, d.WWN.ID)
	}
	if d.SmartStatus != nil {
		p := d.SmartStatus.Passed
		s.Passed = &p
	}
	if d.Temperature != nil {
		t := d.Temperature.Current
		s.TempC = &t
	}
	if d.PowerOnTime != nil {
		h := d.PowerOnTime.Hours
		s.PowerOnHours = &h
	}
	if d.ATAAttributes != nil {
		s.Attributes = d.ATAAttributes.Table
	}
	if l := d.NVMeLog; l != nil {
		wear := l.PercentageUsed
		// NVMe data units are 1000 512-byte blocks.
		written := l.DataUnitsWritten * 512000
		media := l.MediaErrors
		s.NVMeWearPct, s.NVMeWrittenBytes, s.NVMeMediaErrors = &wear, &written, &media
	}
	s.SMR = IsKnownSMR(d.ModelFamily, d.ModelName)
	return s, nil
}

// knownSMR matches drive-managed SMR models that do not advertise it
// (WD Red EFAX, Seagate Barracuda/Archive DM00x/AS000x, Toshiba P300/DT02).
var knownSMR = regexp.MustCompile(`(?i)\bWDC WD[2-6]0EFAX\b|\bST\d+DM00[4-9]\b|\bST\d+AS000\d\b|\bST\d+LM0(15|24|48)\b|\bTOSHIBA HDWD1[0-9]0\b|\bDT02ABA\d+\b`)

// IsKnownSMR reports whether a model family/name is known SMR.
func IsKnownSMR(family, model string) bool {
	return strings.Contains(strings.ToUpper(family), "SMR") || knownSMR.MatchString(model)
}

// Smartctl runs `smartctl -j -a dev` and parses it, tolerating the
// non-fatal exit bits smartctl uses to report disk state.
func Smartctl(ctx context.Context, r Runner, dev string) (*SMARTInfo, error) {
	return SmartctlWith(ctx, r, dev)
}

// SmartctlWith is Smartctl with extra smartctl options before the device,
// e.g. "-n", "standby" to leave spun-down disks asleep (smartctl then
// exits with bit 1 set and the call fails).
func SmartctlWith(ctx context.Context, r Runner, dev string, opts ...string) (*SMARTInfo, error) {
	args := append(append([]string{"-j", "-a"}, opts...), dev)
	b, err := r.Run(ctx, "smartctl", args...)
	var ee *ExitError
	if errors.As(err, &ee) && len(ee.Stdout) > 0 {
		if ee.Code&smartctlFatalBits == 0 {
			b, err = ee.Stdout, nil
		} else if msg := smartctlMessage(ee.Stdout); msg != "" && strings.TrimSpace(ee.Stderr) == "" {
			err = &smartctlError{ExitError: ee, reason: msg}
		}
	}
	if err != nil {
		return nil, err
	}
	return ParseSmartctl(b)
}

// smartctlError is a fatal smartctl exit whose reason smartctl -j reported
// in its JSON messages instead of on stderr, such as "Unable to detect
// device type". It unwraps to the *ExitError, whose Stderr stays empty.
type smartctlError struct {
	*ExitError
	reason string
}

func (e *smartctlError) Error() string {
	return fmt.Sprintf("%s: exit status %d: %s", e.Cmd, e.Code, e.reason)
}

func (e *smartctlError) Unwrap() error { return e.ExitError }

// smartctlMessage is the first message in smartctl -j output, or "".
func smartctlMessage(b []byte) string {
	var d smartDoc
	if json.Unmarshal(b, &d) != nil || len(d.Smartctl.Messages) == 0 {
		return ""
	}
	return d.Smartctl.Messages[0].String
}
