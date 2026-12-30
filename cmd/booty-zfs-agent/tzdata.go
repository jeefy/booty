package main

// Embedded zoneinfo so a CRON_TZ= replication schedule works in the
// Alpine agent image, which has no /usr/share/zoneinfo.
import _ "time/tzdata"
