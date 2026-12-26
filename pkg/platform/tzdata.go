package platform

// Embedded zoneinfo so kured.timeZone validation works in minimal images
// without /usr/share/zoneinfo.
import _ "time/tzdata"
