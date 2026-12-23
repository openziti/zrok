package accountscenario

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/controller/emailUi"
	"github.com/openziti/zrok/v2/util"
)

// warning is what a limit warning email reports, as the limits agent's warning action words it
type warning struct {
	receivedText, sentText, totalText string
	total                             int64
	threshold                         string
	thresholdBytes                    int64
	period                            time.Duration
}

// reachesThreshold is whether the reported total reaches the reported threshold, both read at the one decimal place
// util.BytesToSize writes them with. the limits agent warns when the exact total reaches the threshold, and rounding
// both to that precision keeps the order
func (w *warning) reachesThreshold() bool {
	return w.total >= w.thresholdBytes
}

const sizePattern = `(-?[0-9]+(?:\.[0-9])? [kMGTPE]?B)`

var (
	usageSentence     = regexp.MustCompile(`Your account has received ` + sizePattern + ` and sent ` + sizePattern + ` \(for a total of ` + sizePattern + `\), which has triggered a transfer limit warning\.`)
	thresholdSentence = regexp.MustCompile(`totalling not more than ` + sizePattern + ` for each ([0-9hms.]+)\.`)
)

func parseWarning(html string) (*warning, error) {
	usage := usageSentence.FindStringSubmatch(html)
	if usage == nil {
		return nil, fmt.Errorf("the warning does not report the account's usage in the expected form")
	}
	threshold := thresholdSentence.FindStringSubmatch(html)
	if threshold == nil {
		return nil, fmt.Errorf("the warning does not report the threshold and period in the expected form")
	}
	total, err := parseSize(usage[3])
	if err != nil {
		return nil, err
	}
	thresholdBytes, err := parseSize(threshold[1])
	if err != nil {
		return nil, err
	}
	period, err := time.ParseDuration(threshold[2])
	if err != nil {
		return nil, fmt.Errorf("the warning's period '%v' is not a duration", threshold[2])
	}
	return &warning{receivedText: usage[1], sentText: usage[2], totalText: usage[3], total: total,
		threshold: threshold[1], thresholdBytes: thresholdBytes, period: period}, nil
}

// parseSize reads util.BytesToSize's form back into bytes, to the precision it was written with
func parseSize(s string) (int64, error) {
	number, unit, ok := strings.Cut(s, " ")
	if !ok {
		return 0, fmt.Errorf("'%v' is not a size", s)
	}
	v, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0, fmt.Errorf("'%v' is not a size", s)
	}
	multiplier := 1.0
	if prefix := strings.TrimSuffix(unit, "B"); prefix != "" {
		i := strings.Index("kMGTPE", prefix)
		if i < 0 || len(prefix) != 1 {
			return 0, fmt.Errorf("'%v' is not a size", s)
		}
		for ; i >= 0; i-- {
			multiplier *= 1000
		}
	}
	return int64(math.Round(v * multiplier)), nil
}

func TestParseSizeReadsBytesToSize(t *testing.T) {
	for _, n := range []int64{0, 999, 1000, 1048576, 4194304 + 12345, 5 << 30} {
		got, err := parseSize(util.BytesToSize(n))
		if err != nil {
			t.Fatal(err)
		}
		// one decimal place: within 5% of the unit
		if diff := got - n; diff > n/20+1 || diff < -(n/20+1) {
			t.Errorf("'%v' read back as %d, not about %d", util.BytesToSize(n), got, n)
		}
	}
	for _, bad := range []string{"", "12", "1.0 XB", "x MB", "1.0 kkB"} {
		if _, err := parseSize(bad); err == nil {
			t.Errorf("'%v' was read as a size", bad)
		}
	}
}

// renderWarning renders a warning as the controller does: the warning action's sentences, for unlimited rx and tx
// and a total threshold, merged into the real template
func renderWarning(t *testing.T, rx, tx, threshold int64, period time.Duration) string {
	t.Helper()
	detail := fmt.Sprintf(`<p style="text-align: left;">Your account has received %v and sent %v (for a total of %v), which has triggered a transfer limit warning.</p>
<p style="text-align: left;">This zrok instance only allows an account to receive (store.Unlimited bytes), send (store.Unlimited bytes), totalling not more than %v for each %v.</p>
`, util.BytesToSize(rx), util.BytesToSize(tx), util.BytesToSize(rx+tx), util.BytesToSize(threshold), period)
	html, err := emailUi.WarningEmail{EmailAddress: "scenario-1-mail@zrok.internal", Detail: detail, Version: "v2.0.0-test"}.MergeTemplate("limitWarning.gohtml")
	if err != nil {
		t.Fatal(err)
	}
	return html
}

func TestParseWarningReadsTheRenderedWarning(t *testing.T) {
	html := renderWarning(t, 81234, 4321987, 1048576, time.Hour)
	w, err := parseWarning(html)
	if err != nil {
		t.Fatal(err)
	}
	if w.receivedText != "81.2 kB" || w.sentText != "4.3 MB" || w.totalText != "4.4 MB" || w.total != 4400000 {
		t.Errorf("read usage '%v', '%v', '%v' (%d)", w.receivedText, w.sentText, w.totalText, w.total)
	}
	if w.threshold != util.BytesToSize(1048576) || w.thresholdBytes != 1000000 || w.period != time.Hour {
		t.Errorf("read threshold '%v' (%d) for each '%v'", w.threshold, w.thresholdBytes, w.period)
	}
	if _, err := parseWarning(strings.Replace(html, "which has triggered", "which triggered", 1)); err == nil {
		t.Error("a warning without the usage sentence was read")
	}
}

// a total that reaches the threshold reaches it at the formatter's precision too; a total below the threshold's
// formatted value does not, however close (950.0 kB is within 10% of 1 MiB)
func TestWarningReachesThresholdAtTheFormattersPrecision(t *testing.T) {
	const threshold = 1048576
	for _, c := range []struct {
		rx, tx int64
		want   bool
	}{
		{threshold / 2, threshold / 2, true},
		{4 * threshold, 12345, true},
		{threshold - 1, 0, true}, // '1.0 MB', indistinguishable from the threshold at one decimal place
		{999949, 0, false},       // '999.9 kB'
		{949999, 0, false},       // '950.0 kB'
		{0, 0, false},
	} {
		w, err := parseWarning(renderWarning(t, c.rx, c.tx, threshold, time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if got := w.reachesThreshold(); got != c.want {
			t.Errorf("a total of '%v' against '%v': reaches %v, not %v", w.totalText, w.threshold, got, c.want)
		}
	}
}
