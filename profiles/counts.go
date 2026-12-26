package profiles

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	rule       = regexp.MustCompile(`^[-=+ ]+$`)
	promptLine = regexp.MustCompile(`^(?:<[^>]+>|\[[^\]]+\]|\S+[#>])$`)
)

// tableLines returns the nonblank rows after the first header line.
func tableLines(text string, header *regexp.Regexp) ([]string, bool) {
	var lines []string
	seen := false
	for line := range strings.SplitSeq(text, "\n") {
		if !seen {
			seen = header.MatchString(line)
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" || rule.MatchString(line) || promptLine.MatchString(line) {
			continue
		}
		lines = append(lines, line)
	}
	return lines, seen
}

var (
	comwareHeader   = regexp.MustCompile(`(?i)^\s*(?:System Name\s+Local Interface\b|(?:Local Interface|LocalIf)\s+)`)
	comwareNameLead = regexp.MustCompile(`(?im)^[ \t]*System Name[ \t]+Local Interface\b`)
	comwarePort     = regexp.MustCompile(`(?i)^(?:[A-Za-z][A-Za-z-]*\d+(?:/\d+)+|(?:Bridge-Aggregation|BAGG|Route-Aggregation|RAGG)\d+)(?:[:.]\d+)*$`)
)

func comwareCount(text string) (int, bool) {
	lines, seen := tableLines(text, comwareHeader)
	if !seen {
		return -1, false
	}
	col := 0
	if comwareNameLead.MatchString(text) {
		col = 1
	}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) <= col || !comwarePort.MatchString(f[col]) {
			return -1, false
		}
	}
	return len(lines), len(lines) == 0
}

var (
	cdpNone    = regexp.MustCompile(`(?im)^[ \t]*no cdp neighbors[.]?[ \t]*\r?$`)
	cdpTotal   = regexp.MustCompile(`(?im)^[ \t]*Total cdp entries displayed[ \t]*:[ \t]*(\d+)[ \t]*\r?$`)
	iosRecord  = regexp.MustCompile(`(?im)^\s*Device ID:\s*\S+`)
	nxosRecord = regexp.MustCompile(`(?im)^\s*Device[ -]ID:`)
)

func iosCount(text string) (int, bool) {
	return cdpCount(text, iosRecord)
}

func nxosCount(text string) (int, bool) {
	return cdpCount(text, nxosRecord)
}

func cdpCount(text string, record *regexp.Regexp) (int, bool) {
	n := len(record.FindAllStringIndex(text, -1))
	return checkedCount(text, cdpTotal, n, cdpNone.MatchString(text))
}

// Every declared total must agree with the independently counted records.
// An explicit empty-table notice also rules out any positive count.
func checkedCount(text string, totals *regexp.Regexp, n int, empty bool) (int, bool) {
	if empty && n != 0 {
		return -1, false
	}
	for _, m := range totals.FindAllStringSubmatch(text, -1) {
		total, err := strconv.Atoi(m[1])
		if err != nil || total != n {
			return -1, false
		}
		empty = total == 0
	}
	return n, empty
}

var vrpHeader = regexp.MustCompile(`(?i)^[ \t]*Local Intf[ \t]+Neighbor Dev[ \t]+Neighbor Intf[ \t]+Exptime`)

func vrpCount(text string) (int, bool) {
	lines, seen := tableLines(text, vrpHeader)
	return len(lines), seen && len(lines) == 0
}

var (
	lldpNone    = regexp.MustCompile(`(?im)^[ \t]*No LLDP neighbors\.?[ \t]*\r?$`)
	lldpDetail  = regexp.MustCompile(`(?im)^[ \t]*(?:Chassis ID|Port ID|System name)[ \t]*:`)
	junosTotal  = regexp.MustCompile(`(?im)^[ \t]*Total entries displayed[ \t]*:[ \t]*(\d+)[ \t]*\r?$`)
	junosRecord = regexp.MustCompile(`(?im)^[ \t]*Local Interface[ \t]*:`)
)

func junosCount(text string) (int, bool) {
	n := len(junosRecord.FindAllStringIndex(text, -1))
	if n == 0 && lldpDetail.MatchString(text) {
		return -1, false
	}
	return checkedCount(text, junosTotal, n, lldpNone.MatchString(text))
}

var (
	hillstoneSkip   = regexp.MustCompile(`(?i)^(?:System Name\s+Local Interface\b|Total lldp neighbor number:\s*\d+\.?$|[-=+ ]+$|\S+(?:#|\([MBF]\))$|show lldp neighbor-information$)`)
	hillstoneRow    = regexp.MustCompile(`(?i)^\S+\s+(?:(?:x?ethernet|eth|xe)\d+/\d+|(?:aggregate|agg)\d+)(?:\.\d+)?\s`)
	hillstoneTotal  = regexp.MustCompile(`(?im)^[ \t]*Total lldp neighbor number:[ \t]*(\d+)\.?[ \t]*\r?$`)
	hillstoneHeader = regexp.MustCompile(`(?im)^[ \t]*System Name[ \t]+Local Interface\b`)
)

func hillstoneCount(text string) (int, bool) {
	n := 0
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || hillstoneSkip.MatchString(line) {
			continue
		}
		if !hillstoneRow.MatchString(line) {
			return -1, false
		}
		n++
	}
	return checkedCount(text, hillstoneTotal, n, n == 0 && hillstoneHeader.MatchString(text))
}

var (
	panosLocal    = regexp.MustCompile(`(?im)^\s*Local information:\s*$`)
	panosIface    = regexp.MustCompile(`(?im)^\s*Local interface:\s*\S+`)
	panosNeighbor = regexp.MustCompile(`(?im)^\s*Neighbor information:\s*$`)
)

func panosCount(text string) (int, bool) {
	total, blank := 0, 0
	for _, block := range panosLocal.Split(text, -1) {
		if !panosIface.MatchString(block) {
			if lldpDetail.MatchString(block) {
				return -1, false
			}
			continue
		}
		total++
		parts := panosNeighbor.Split(block, 2)
		if len(parts) != 2 {
			continue
		}
		if blankBlock(parts[1]) {
			blank++
		}
	}
	n := total - blank
	none := lldpNone.MatchString(text)
	if none && n != 0 {
		return -1, false
	}
	return n, none || total > 0 && n == 0
}

// blankBlock reports whether s holds nothing but blank and prompt lines.
func blankBlock(s string) bool {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" && !promptLine.MatchString(line) {
			return false
		}
	}
	return true
}
