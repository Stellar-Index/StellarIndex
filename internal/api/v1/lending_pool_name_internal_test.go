package v1

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Stellar-Index/StellarIndex/internal/storage/clickhouse"
)

// Byte escapes, so no invisible rune sits in this source file: U+202E RLO, U+2066 LRI, U+2069 PDI, U+200B ZWSP, U+FEFF BOM,
// U+2028 LINE SEPARATOR, U+2029 PARAGRAPH SEPARATOR.
const (
	rlo  = "\xe2\x80\xae"
	lri  = "\xe2\x81\xa6"
	pdi  = "\xe2\x81\xa9"
	zwsp = "\xe2\x80\x8b"
	bom  = "\xef\xbb\xbf"
	lsep = "\xe2\x80\xa8"
	psep = "\xe2\x80\xa9"

	hangulFiller = "\xe3\x85\xa4" // U+3164
	brailleBlank = "\xe2\xa0\x80" // U+2800
	combAcute    = "\xcc\x81"     // U+0301
)

func TestPoolName_SanitisesForTransport(t *testing.T) {
	long := strings.Repeat("é", poolNameMaxRunes+10)
	for _, tc := range []struct {
		desc, in, want string
	}{
		{"plain", "YieldBlox", "YieldBlox"},
		{"absent", "", ""},
		{"outer spaces", "  Fixed Pool V3 ", "Fixed Pool V3"},
		{"control bytes", "Yield\x00Blox\x07\x1b[31m", "YieldBlox[31m"},
		{"bidi override and isolate", rlo + "olleh" + lri + "x" + pdi, "ollehx"},
		{"zero-width and BOM", "Yi" + zwsp + "eld" + bom, "Yield"},
		{"line and paragraph separators", "a" + lsep + "b" + psep + "c\nd", "abcd"},
		{"invalid UTF-8", "Pool\xff\xfe", "Pool"},
		{"markup kept verbatim", "<script>alert(1)</script>", "<script>alert(1)</script>"},
		{"emoji kept", "Pool \xf0\x9f\x9a\x80", "Pool \xf0\x9f\x9a\x80"},
		{"only controls", rlo + "\x00\n", ""},
		{"capped in runes", long, strings.Repeat("é", poolNameMaxRunes)},
		{"cap counts kept runes", strings.Repeat("\x00", 100) + "ok", "ok"},
		{"Hangul fillers only", hangulFiller + "\xe1\x85\x9f" + "\xe1\x85\xa0" + "\xef\xbe\xa0", ""},
		{"braille blank only", brailleBlank + brailleBlank, ""},
		{"combining mark only", combAcute + combAcute, ""},
		{"bare mark after a space dropped, attached mark kept", "e" + combAcute + " " + combAcute + "x", "e" + combAcute + " x"},
		{"mixed blanks around a name", hangulFiller + "Yield" + brailleBlank + "Blox" + hangulFiller, "YieldBlox"},
		{"punctuation only", "<>!!", ""},
	} {
		got := poolName(&clickhouse.PoolInstance{Name: tc.in})
		if got != tc.want {
			t.Errorf("%s: poolName(%q) = %q, want %q", tc.desc, tc.in, got, tc.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: %q is not valid UTF-8", tc.desc, got)
		}
	}
	if got := poolName(nil); got != "" {
		t.Errorf("poolName(nil) = %q, want empty", got)
	}
}
