package notify

import (
	"regexp"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// collectStrings returns every string value of a payload tree.
func collectStrings(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case map[string]any:
		for _, e := range x {
			collectStrings(e, out)
		}
	case []any:
		for _, e := range x {
			collectStrings(e, out)
		}
	case []map[string]any:
		for _, e := range x {
			collectStrings(e, out)
		}
	}
}

// liveMarkup matches a [ or ] that no backslash escapes.
var liveMarkup = regexp.MustCompile(`(?:^|[^\\])[\[\]]`)

func hostileNotificationData() *NotificationData {
	data := createTestNotificationData()
	data.ErrorCount, data.WarningCount = 1, 1
	data.Hostname = "pve.<!channel> <!here> <https://evil.example|click> [x](https://evil.example)"
	data.LocalStatusSummary = "<!channel> [l](https://evil.example)"
	data.PBSEnabled = true
	data.PBSStatusSummary = "<!channel> [p](https://evil.example)"
	data.ScriptVersion = "1.0 <!here> [s](https://evil.example)"
	data.NewVersionAvailable = true
	data.LatestVersion = "v9 <!everyone> [v](https://evil.example)"
	data.CurrentVersion = "v1"
	data.LogCategories = []LogCategory{{
		Type:    "WARNING",
		Label:   "named a.```\n[go](https://evil.example) <!channel> <https://evil.example|here> not rotated",
		Count:   1,
		Example: "x",
	}}
	return data
}

func TestChatPayloadsEscapeEveryDynamicValue(t *testing.T) {
	logger := logging.New(types.LogLevelError, false)
	data := hostileNotificationData()
	type builder func(*NotificationData, *logging.Logger) (map[string]any, error)
	cases := []struct {
		name  string
		build builder
		bad   []string
	}{
		{"slack", buildSlackPayload, []string{"<!channel>", "<!here>", "<!everyone>", "<https://", "<!here>"}},
		{"discord", buildDiscordPayload, []string{"```\n[go]", "a.```"}},
		{"teams", buildTeamsPayload, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := tc.build(data, logger)
			if err != nil {
				t.Fatal(err)
			}
			var all []string
			collectStrings(payload, &all)
			joined := strings.Join(all, "\n")
			// A fence shows its content literally: only the text outside it can be live.
			var outside []string
			for _, str := range all {
				if !strings.HasPrefix(str, "```") && !strings.HasPrefix(str, "ProxSave v") {
					outside = append(outside, str)
				}
			}
			markup := strings.ReplaceAll(strings.Join(outside, "\n"), "[WARNING]", "")
			for _, bad := range tc.bad {
				if strings.Contains(joined, bad) {
					t.Errorf("%s payload carries live markup %q:\n%s", tc.name, bad, joined)
				}
			}
			if tc.name != "slack" && liveMarkup.MatchString(markup) {
				t.Errorf("%s payload has an unescaped [ ] or <: %q\n%s", tc.name, liveMarkup.FindString(markup), joined)
			}
			if !strings.Contains(joined, "evil.example") {
				t.Errorf("%s payload lost the value instead of escaping it", tc.name)
			}
		})
	}
}

// The Discord fence of Top Issues must stay one fence whatever the label holds.
func TestDiscordTopIssuesFenceCannotBeClosedByALabel(t *testing.T) {
	logger := logging.New(types.LogLevelError, false)
	data := createTestNotificationData()
	data.LogCategories = []LogCategory{{Type: "WARNING", Label: "a ``` b ``` c", Count: 2}}
	payload, err := buildDiscordPayload(data, logger)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	collectStrings(payload, &all)
	for _, s := range all {
		if strings.HasPrefix(s, "```") && strings.Count(s, "```") != 2 {
			t.Fatalf("fence closed early: %q", s)
		}
	}
}

// Ordinary values render as they always did.
func TestChatPayloadsLeaveOrdinaryValuesAlone(t *testing.T) {
	logger := logging.New(types.LogLevelError, false)
	data := createTestNotificationData()
	data.Hostname = "pve-host.example.lan"
	data.ErrorCount, data.WarningCount = 1, 1
	data.LogCategories = []LogCategory{{Type: "WARNING", Label: "Collector - one warning (see log)", Count: 2}}
	for name, build := range map[string]func(*NotificationData, *logging.Logger) (map[string]any, error){
		"slack": buildSlackPayload, "discord": buildDiscordPayload, "teams": buildTeamsPayload,
	} {
		payload, err := build(data, logger)
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		collectStrings(payload, &all)
		joined := strings.Join(all, "\n")
		for _, want := range []string{"pve-host.example.lan", "Collector - one warning (see log)"} {
			if !strings.Contains(joined, want) {
				t.Errorf("%s: ordinary value %q changed:\n%s", name, want, joined)
			}
		}
	}
}

// A backslash is escaped first, so a value cannot cancel the escape of the character after it.
func TestChatEscapersEscapeTheBackslashFirst(t *testing.T) {
	if got := escDiscord(`\[x]`); got != `\\\[x\]` {
		t.Errorf("escDiscord = %q", got)
	}
	if got := escTeams(`\[x]`); got != `\\\[x\]` {
		t.Errorf("escTeams = %q", got)
	}
	if got := escSlack(`a&b<c>`); got != `a&amp;b&lt;c&gt;` {
		t.Errorf("escSlack = %q", got)
	}
}
