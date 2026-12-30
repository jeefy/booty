package server

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/jeefy/booty/pkg/auth"
	"github.com/jeefy/booty/pkg/config"
	"github.com/jeefy/booty/pkg/hardware"
	"github.com/spf13/viper"
)

// errBluefinInstallChanged is markBluefinInstalledIf's answer when the
// host's install changed after the caller checked it.
var errBluefinInstallChanged = errors.New("the host's install changed")

// bluefinInstalledURL is where mac's booty-install.service reports that
// systemd-sysinstall wrote disk. The disk ties the report to the install
// it is about (handleBluefinInstalled). It is query-escaped except for '/'
// and ':', so the usual /dev, by-id and by-path names read as they are.
func bluefinInstalledURL(mac, disk string) string {
	q := strings.NewReplacer("%2F", "/", "%3A", ":").Replace(url.QueryEscape(disk))
	return bluefinDirURL(mac) + "/" + bluefinInstalledName + "?disk=" + q
}

// handleBluefinInstalled answers POST /bluefin/<mac>/installed?disk=<disk>,
// which booty-install.service sends once systemd-sysinstall has written the
// disk, before it reboots into it (bluefinInstallReport decides). Every
// POST is audited: the route is public, so the auth middleware audits none
// of it, and the report changes a host. The answer is {"status":"ok"} or
// an error, never the host record.
func (s *Server) handleBluefinInstalled(w http.ResponseWriter, r *http.Request, mac string) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	status, msg := bluefinInstallReport(r, mac)
	s.auditBluefinInstalled(r, mac, status)
	if status != http.StatusOK {
		writeError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// bluefinInstallReport decides an install success report and logs why; it
// returns the HTTP status and, for a refusal, the error. Under
// --doInstallClearOn=next-boot and booted the report marks the host
// installed, so its very next netboot is sent to the disk however short
// the install was; bluefinInstallDone stays the fallback for a report that
// never arrives. Under ignition the Ignition fetch already counted the
// install, and an installed host has nothing left to count: both get 200
// and nothing changes, so a retry whose first answer was lost is harmless.
// Otherwise the report counts only for the install it is about: one Booty
// served (installServedAt) and still wants (doInstall with installDisk, on
// EFI), to the disk the unit was rendered with. A report an operator's
// change to the host overtook gets 409, and the check runs again inside
// the update. The sender's address is not checked: the live system may
// have another address than its install boot's fetches recorded, and an
// anonymous POST /booted or bluefin-node.ign fetch moves the recorded one
// anyway. The report is not a boot: it records neither booted nor the IP.
// A refusal is a 4xx, which the unit does not retry.
func bluefinInstallReport(r *http.Request, mac string) (int, string) {
	ip, disk := remoteIP(r), r.URL.Query().Get("disk")
	if isPreview(r) {
		return http.StatusBadRequest, "the install report has no preview"
	}
	host, ok := hardware.Get(mac)
	if !ok || host.OS != "bluefin" {
		slog.Warn("Install success report for a host not registered as bluefin; ignoring it", "mac", mac, "ip", ip)
		return http.StatusNotFound, "host not registered as bluefin"
	}
	switch {
	case host.Installed() && !host.DoInstall:
		slog.Info("Install success report for a host already installed; nothing to do", "mac", mac, "ip", ip)
		return http.StatusOK, ""
	case viper.GetString(config.DoInstallClearOn) == config.ClearOnIgnition:
		slog.Info("Install success report; --doInstallClearOn=ignition counts the install at the Ignition fetch, nothing to do", "mac", mac, "ip", ip)
		return http.StatusOK, ""
	}
	pending := func(h *hardware.Host) bool {
		return bluefinInstallsNow(h) && h.InstallServedAt != "" && h.InstallDisk == disk
	}
	if !pending(host) {
		slog.Warn("Install success report for an install that is not pending; ignoring it", "mac", mac, "ip", ip, "disk", disk, "doInstall", host.DoInstall, "installDisk", host.InstallDisk, "installServedAt", host.InstallServedAt)
		return http.StatusConflict, "no install of this disk is pending for this host"
	}
	updated, err := markBluefinInstalledIf(mac, "install reported success", pending)
	switch {
	case errors.Is(err, errBluefinInstallChanged):
		slog.Warn("Install success report for an install that changed while it was answered; ignoring it", "mac", mac, "ip", ip, "disk", disk)
		return http.StatusConflict, "the host's install changed while the report was answered"
	case errors.Is(err, hardware.ErrNotFound):
		return http.StatusNotFound, "host not registered as bluefin"
	case updated == nil:
		return http.StatusInternalServerError, "failed to update host"
	}
	return http.StatusOK, ""
}

// auditBluefinInstalled appends a report to the audit log: ok for a 2xx,
// error otherwise. The install boot carries no credentials, so the entry
// is anonymous.
func (s *Server) auditBluefinInstalled(r *http.Request, mac string, status int) {
	if s.auth == nil || s.auth.Audit == nil {
		return
	}
	result := "ok"
	if status >= 400 {
		result = "error"
	}
	s.auth.Audit.Record(auth.AuditEntry{
		Time: s.now().UTC(), Role: auth.RoleNone, Method: r.Method, Route: r.URL.Path, Target: "mac=" + mac,
		Status: status, Result: result, Remote: r.RemoteAddr, Auth: "anonymous",
	})
}
