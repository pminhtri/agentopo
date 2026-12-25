package runtime

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

const (
	kiB = 1024
	miB = 1024 * kiB
	giB = 1024 * miB
	tiB = 1024 * giB

	kB = 1000
	mB = 1000 * kB
	gB = 1000 * mB
	tB = 1000 * gB
)

// ParseBytes parses human-readable byte sizes such as "512m", "4g", "42.5MiB", or "1024kB".
func ParseBytes(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty byte size %q", raw)
	}

	splitIdx := len(s)
	for i, r := range s {
		if !unicode.IsDigit(r) && r != '.' {
			splitIdx = i
			break
		}
	}

	numPart := strings.TrimSpace(s[:splitIdx])
	unitPart := strings.ToLower(strings.TrimSpace(s[splitIdx:]))
	if numPart == "" {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}

	val, err := strconv.ParseFloat(numPart, 64)
	if err != nil || val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("invalid numeric value in byte size %q", raw)
	}

	mult, err := unitMultiplier(unitPart)
	if err != nil {
		return 0, fmt.Errorf("invalid unit in byte size %q: %w", raw, err)
	}

	return uint64(math.Round(val * float64(mult))), nil
}

// FormatBytes formats a byte count into a compact human-readable IEC string (e.g. "45.2MiB").
func FormatBytes(b uint64) string {
	switch {
	case b >= giB:
		return fmt.Sprintf("%.2fGiB", float64(b)/float64(giB))
	case b >= miB:
		return fmt.Sprintf("%.1fMiB", float64(b)/float64(miB))
	case b >= kiB:
		return fmt.Sprintf("%.1fKiB", float64(b)/float64(kiB))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

func unitMultiplier(unit string) (uint64, error) {
	switch unit {
	case "", "b":
		return 1, nil
	case "k", "kib":
		return kiB, nil
	case "kb":
		return kB, nil
	case "m", "mib":
		return miB, nil
	case "mb":
		return mB, nil
	case "g", "gib":
		return giB, nil
	case "gb":
		return gB, nil
	case "t", "tib":
		return tiB, nil
	case "tb":
		return tB, nil
	default:
		return 0, fmt.Errorf("unknown unit %q", unit)
	}
}
