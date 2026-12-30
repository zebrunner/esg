package utils

import (
	"fmt"
	"strings"
	"time"
)

func FormatDuration(d time.Duration) string {
	units := []struct {
		name string
		size time.Duration
	}{{"hour", time.Hour}, {"minute", time.Minute}, {"second", time.Second}}

	parts := make([]string, 0, len(units))
	for _, unit := range units {
		count := d / unit.size
		d %= unit.size
		if count == 1 {
			parts = append(parts, "1 "+unit.name)
		} else if count > 1 {
			parts = append(parts, fmt.Sprintf("%d %ss", count, unit.name))
		}
	}
	if len(parts) == 0 {
		return "less than 1 second"
	}
	return strings.Join(parts, " ")
}
