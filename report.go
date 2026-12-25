//go:build !stage1

package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

// Stage 0 says what it does in instances/<id>/report, so that nobody needs the serial console. The first
// line is "<time> <commit> <word>". The last lines that the boot service logged follow. The words:
const (
	runs  = "runs"  // stage 0 has started, or tries again
	stays = "stays" // it does nothing more and waits for the operator
	left  = "left"  // it reboots into stage 1
)

// journal returns the last lines of the boot service. --sync waits for the lines that are on their way.
var journal = func(ctx context.Context) ([]byte, error) {
	if err := exec.CommandContext(ctx, "journalctl", "--sync").Run(); err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, "journalctl", "--boot", "--lines", "10", "--output", "cat", "--no-pager",
		"_SYSTEMD_UNIT=ec2-install-boot.service").Output()
}

// selfReport writes the report. Its time limit is short: a boot does not wait long for a report.
func selfReport(ctx context.Context, word string) error {
	if word != runs && word != stays && word != left {
		return fmt.Errorf("the report is %s, %s or %s, not %q", runs, stays, left, word)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lines, err := journal(ctx)
	if err != nil {
		lines = fmt.Appendf(nil, "the journal cannot be read: %v\n", err)
	}
	t, err := openThisInstance(ctx)
	if err != nil {
		return err
	}
	first := fmt.Sprintf("%s %s %s\n", time.Now().UTC().Format(time.RFC3339), version, word)
	return t.bucket.put(ctx, instanceFile(t.id, "report"), append([]byte(first), lines...), nil)
}

// report is a report as the operator reads it. The zero value means that there is none.
type report struct {
	word, time, commit string
	lines              []string
}

// parseReport takes nothing for granted: every system on the instance can write this file. Control
// characters go, because the lines end up on the terminal of the operator.
func parseReport(data []byte) report {
	text := strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, string(bytes.ToValidUTF8(data, []byte("?"))))
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	first := strings.Fields(lines[0])
	if len(first) != 3 || first[2] != runs && first[2] != stays && first[2] != left {
		return report{}
	}
	return report{word: first[2], time: first[0], commit: first[1], lines: lines[1:]}
}
