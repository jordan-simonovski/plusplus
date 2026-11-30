package parser

import "testing"

func TestParseUserMentions(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantUserID string
		wantRun    string
		ok         bool
	}{
		{
			name:       "parses mention with pluses",
			input:      "thanks <@U123> +++++",
			wantUserID: "U123",
			wantRun:    "+++++",
			ok:         true,
		},
		{
			name:       "parses mention with minuses",
			input:      "hey <@U555> ---",
			wantUserID: "U555",
			wantRun:    "---",
			ok:         true,
		},
		{
			name:       "parses mention with em dash",
			input:      "hey <@U777> \u2014",
			wantUserID: "U777",
			wantRun:    "\u2014",
			ok:         true,
		},
		{
			name:  "rejects missing symbol run",
			input: "<@U123> hello",
			ok:    false,
		},
	}

	multiTests := []struct {
		name    string
		input   string
		want    []mention
		wantLen int
	}{
		{
			name:    "two recipients in one message",
			input:   "Bravo <@U1> ++++++ , from <@U2> +++++",
			wantLen: 2,
			want: []mention{
				{TargetUserID: "U1", SymbolRun: "++++++"},
				{TargetUserID: "U2", SymbolRun: "+++++"},
			},
		},
		{
			name:    "mentions in a row share the run",
			input:   "<@U1> <@U2>   <@U3> +++++",
			wantLen: 3,
			want: []mention{
				{TargetUserID: "U1", SymbolRun: "+++++"},
				{TargetUserID: "U2", SymbolRun: "+++++"},
				{TargetUserID: "U3", SymbolRun: "+++++"},
			},
		},
		{
			name:    "each mention with its own run",
			input:   "<@U1> ++++ <@U2> ---",
			wantLen: 2,
			want: []mention{
				{TargetUserID: "U1", SymbolRun: "++++"},
				{TargetUserID: "U2", SymbolRun: "---"},
			},
		},
		{
			name:    "a newline ends the row",
			input:   "cc <@U1>\n<@U2> ++",
			wantLen: 1,
			want:    []mention{{TargetUserID: "U2", SymbolRun: "++"}},
		},
		{
			name:    "the run may sit on the next line",
			input:   "<@U1> <@U2>\n++",
			wantLen: 2,
			want:    []mention{{TargetUserID: "U1", SymbolRun: "++"}, {TargetUserID: "U2", SymbolRun: "++"}},
		},
		{
			name:    "noise after a row drops the whole row",
			input:   "<@U1> <@U2> ---++",
			wantLen: 0,
		},
		{
			name:    "words between mentions break the group",
			input:   "thanks <@U1> for helping <@U2> ++",
			wantLen: 1,
			want:    []mention{{TargetUserID: "U2", SymbolRun: "++"}},
		},
		{
			name:    "four recipients mixed plus and minus",
			input:   "<@U1> +++ <@U2> +++++ <@U3> ++++ <@U4> ----",
			wantLen: 4,
			want: []mention{
				{TargetUserID: "U1", SymbolRun: "+++"},
				{TargetUserID: "U2", SymbolRun: "+++++"},
				{TargetUserID: "U3", SymbolRun: "++++"},
				{TargetUserID: "U4", SymbolRun: "----"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := firstUserMention(tt.input)
			if ok != tt.ok {
				t.Fatalf("unexpected parse status: got %v want %v", ok, tt.ok)
			}
			if !tt.ok {
				return
			}
			if got.TargetUserID != tt.wantUserID || got.SymbolRun != tt.wantRun {
				t.Fatalf("unexpected parse result: got %+v", got)
			}
		})
	}

	for _, tt := range multiTests {
		t.Run(tt.name, func(t *testing.T) {
			got := userMentions(tt.input)
			if len(got) != tt.wantLen {
				t.Fatalf("unexpected length: got %d want %d", len(got), tt.wantLen)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("unexpected parse result at %d: got %+v want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestParseKarmaSegmentsIncludesSubteams(t *testing.T) {
	got := ParseKarmaSegments("<!subteam^S0614TZR72F|@admins> ++++")
	if len(got) != 1 || got[0].Kind != KarmaSegmentSubteam || got[0].SubteamID != "S0614TZR72F" || got[0].SymbolRun != "++++" {
		t.Fatalf("unexpected segment: %+v", got)
	}

	mixed := ParseKarmaSegments("<@U1> ++ <!subteam^S9|@grp> ---")
	if len(mixed) != 2 {
		t.Fatalf("want 2 segments, got %d", len(mixed))
	}
	if mixed[0].Kind != KarmaSegmentUser || mixed[0].UserID != "U1" || mixed[0].SymbolRun != "++" {
		t.Fatalf("seg0: %+v", mixed[0])
	}
	if mixed[1].Kind != KarmaSegmentSubteam || mixed[1].SubteamID != "S9" || mixed[1].SymbolRun != "---" {
		t.Fatalf("seg1: %+v", mixed[1])
	}
}

func TestParseKarmaSegmentsGroupsUsersAndSubteams(t *testing.T) {
	got := ParseKarmaSegments("<@U1> <!subteam^S9|@grp> ++")
	if len(got) != 2 || got[0].UserID != "U1" || got[1].SubteamID != "S9" || got[0].SymbolRun != "++" || got[1].SymbolRun != "++" {
		t.Fatalf("unexpected: %+v", got)
	}
}

func TestParseKarmaSegmentsRejectsMixedPlusMinusNoise(t *testing.T) {
	garbage := "<@UBOT> ---++--++++++----×÷xxxooo"
	if seg := ParseKarmaSegments(garbage); len(seg) != 0 {
		t.Fatalf("expected no segments, got %+v", seg)
	}
}

func TestParseKarmaSegmentsAllowsMinusThenWords(t *testing.T) {
	got := ParseKarmaSegments("<@U9> --- thanks")
	if len(got) != 1 || got[0].UserID != "U9" || got[0].SymbolRun != "---" {
		t.Fatalf("unexpected: %+v", got)
	}
}

func TestDedupeKarmaSegments(t *testing.T) {
	in := []KarmaSegment{
		{Kind: KarmaSegmentUser, UserID: "U1", SymbolRun: "++"},
		{Kind: KarmaSegmentUser, UserID: "U1", SymbolRun: "+++"},
	}
	got := DedupeKarmaSegments(in)
	if len(got) != 1 || got[0].SymbolRun != "++" {
		t.Fatalf("want first segment only, got %+v", got)
	}
}

// mention is one user karma segment, for comparing parse results in these tests.
type mention struct {
	TargetUserID string
	SymbolRun    string
}

func userMentions(text string) []mention {
	var out []mention
	for _, s := range ParseKarmaSegments(text) {
		if s.Kind == KarmaSegmentUser {
			out = append(out, mention{TargetUserID: s.UserID, SymbolRun: s.SymbolRun})
		}
	}
	return out
}

func firstUserMention(text string) (mention, bool) {
	all := userMentions(text)
	if len(all) == 0 {
		return mention{}, false
	}
	return all[0], true
}

func TestParseUserMentionsListsEachPersonOnce(t *testing.T) {
	text := "thanks <@U1> and <@W2|sam>, cc <!subteam^S9|team> <!here> <@U1> <#C1|general>"
	got := ParseUserMentions(text)
	if len(got) != 2 || got[0] != "U1" || got[1] != "W2" {
		t.Fatalf("mentions = %v, want [U1 W2]", got)
	}
	if got := ParseUserMentions("no one here"); got != nil {
		t.Fatalf("a message without mentions should give none, got %v", got)
	}
}
