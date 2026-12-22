package textutil

import (
	"fmt"
	"time"
)

// Size writes a byte count in the largest binary unit that keeps it at one or more, with a space before the unit: "512 bytes", "1.5 KiB", "489 KiB", "10 MiB". Every size a person or the model reads goes through here, so one file never shows as "1.5 KB" in one place and "1.5 KiB" in another. One decimal is kept below ten, where it still changes the meaning.
func Size(bytes int64) string {
	if bytes < 1<<10 {
		if bytes == 1 {
			return "1 byte"
		}
		return fmt.Sprintf("%d bytes", bytes)
	}
	value, unit := float64(bytes)/(1<<10), "KiB"
	for _, next := range []string{"MiB", "GiB", "TiB"} {
		if value < 1<<10 {
			break
		}
		value, unit = value/(1<<10), next
	}
	if value < 10 {
		return fmt.Sprintf("%.1f %s", value, unit)
	}
	return fmt.Sprintf("%.0f %s", value, unit)
}

// Duration writes a duration in seconds with one decimal and a space before the unit, such as "4.2 s". Short commands then read "0.0 s" rather than switching units, so a label always has the same shape.
func Duration(duration time.Duration) string {
	return fmt.Sprintf("%.1f s", duration.Seconds())
}
