//nolint:bodyclose // responses are closed by the harness's t.Cleanup
package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/domain/policy"
)

// Every shipped tool, exercised end to end over a real router against a real
// database.

func TestInitialize(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	resp := h.rpc("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)

	var result struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Capabilities map[string]json.RawMessage `json:"capabilities"`
		Instructions string                     `json:"instructions"`
	}
	if err := json.Unmarshal(resp.Body.Result, &result); err != nil {
		t.Fatalf("initialize did not answer: %s", resp.Raw)
	}
	if result.ProtocolVersion == "" || result.ServerInfo.Name != "heyarr" {
		t.Errorf("handshake = %+v", result)
	}
	// Tools and nothing else. A `resources` capability would be the second
	// read API ADR-0019 exists to prevent.
	if _, ok := result.Capabilities["tools"]; !ok {
		t.Error("no tools capability was advertised")
	}
	for _, unwanted := range []string{"resources", "prompts"} {
		if _, ok := result.Capabilities[unwanted]; ok {
			t.Errorf("%q is advertised; this server is semantic actions, not a browsable API",
				unwanted)
		}
	}
	// The instructions carry §72's boundary, because an agent that does not
	// know what this server cannot see will guess.
	if !strings.Contains(strings.ToLower(result.Instructions), "personal state") {
		t.Error("the instructions should tell an agent what this server cannot see")
	}
}

func TestToolsListIsStableAndDescribesItself(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)

	var first []string
	for range 5 {
		resp := h.rpc("", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		var result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
				Annotations struct {
					ReadOnlyHint  bool   `json:"readOnlyHint"`
					RequiredScope string `json:"heyarr/requiredScope"`
				} `json:"annotations"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(resp.Body.Result, &result); err != nil {
			t.Fatalf("tools/list did not answer: %s", resp.Raw)
		}
		if len(result.Tools) == 0 {
			t.Fatal("no tools were listed")
		}

		names := make([]string, 0, len(result.Tools))
		for _, tool := range result.Tools {
			names = append(names, tool.Name)
			if tool.Description == "" || tool.InputSchema == nil {
				t.Errorf("%s is listed without a description or a schema", tool.Name)
			}
			// The required scope is on the descriptor so an agent can tell
			// "no such verb" from "not with this token" before calling.
			if tool.Annotations.RequiredScope == "" {
				t.Errorf("%s does not say what scope it needs", tool.Name)
			}
		}
		// Stable ordering: an agent diffing the surface between calls should
		// see a change only when the surface changed, and Go randomises map
		// iteration.
		if first == nil {
			first = names
			continue
		}
		if strings.Join(names, ",") != strings.Join(first, ",") {
			t.Fatalf("tools/list is not stable: %v then %v", first, names)
		}
	}
}

// The whole surface is listed whatever the caller holds. A verb that vanished
// for a read token would make the vocabulary depend on the credential, so an
// agent could not learn what exists.
func TestToolsListDoesNotDependOnTheCredential(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	read := h.mint("reader", "read")
	admin := h.mint("admin", "read", "write", "admin")

	list := func(token string) string {
		resp := h.rpc(token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		var result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(resp.Body.Result, &result); err != nil {
			t.Fatalf("tools/list: %s", resp.Raw)
		}
		names := make([]string, 0, len(result.Tools))
		for _, tool := range result.Tools {
			names = append(names, tool.Name)
		}
		return strings.Join(names, ",")
	}
	if list(read) != list(admin) {
		t.Error("the tool surface differs by credential, so an agent cannot learn " +
			"what exists")
	}
}

func TestSearchContent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)

	var out struct {
		Count int `json:"count"`
		Works []struct {
			WorkID string `json:"work_id"`
			Title  string `json:"title"`
		} `json:"works"`
	}
	h.call("", "search_content", `{"query":"arrival"}`).structured(t, &out)
	if out.Count != 1 || out.Works[0].WorkID != workID {
		t.Fatalf("search found %+v", out)
	}

	// Matched against the normalised form, so case and articles do not matter.
	h.call("", "search_content", `{"query":"ARRIVAL"}`).structured(t, &out)
	if out.Count != 1 {
		t.Errorf("search is case-sensitive, so an agent must guess the casing")
	}

	// A search with nothing to search on is refused rather than returning the
	// whole library.
	resp := h.call("", "search_content", `{}`)
	if resp.Body.Error == nil {
		t.Error("a search with no query and no content type should be refused")
	}
}

// get_external_ids (ADR-0050) reads heyarr's stored external ids both ways: an
// entity's ids (forward) and which entity carries an id (reverse). An unknown id
// is a no-match, not an error, so a consumer can probe cheaply.
func TestGetExternalIDs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	h.exec(`INSERT INTO external_ids (id, entity_type, entity_id, source, value)
		VALUES (?, 'work', ?, 'tmdb', '329865')`,
		"01990000-0000-7000-8000-0000000000x1", workID)
	h.exec(`INSERT INTO external_ids (id, entity_type, entity_id, source, value)
		VALUES (?, 'work', ?, 'imdb', 'tt2543164')`,
		"01990000-0000-7000-8000-0000000000x2", workID)

	type row struct {
		Source     string `json:"source"`
		Value      string `json:"value"`
		EntityType string `json:"entity_type"`
		EntityID   string `json:"entity_id"`
	}
	var out struct {
		ExternalIDs []row `json:"external_ids"`
	}

	// Forward: the work's two ids.
	h.call("", "get_external_ids", `{"work_id":"`+workID+`"}`).structured(t, &out)
	if len(out.ExternalIDs) != 2 {
		t.Fatalf("forward lookup found %+v, want 2 ids", out.ExternalIDs)
	}

	// Reverse: tmdb:329865 resolves to the work that carries it.
	h.call("", "get_external_ids", `{"source":"tmdb","value":"329865"}`).structured(t, &out)
	if len(out.ExternalIDs) != 1 ||
		out.ExternalIDs[0].EntityType != "work" || out.ExternalIDs[0].EntityID != workID {
		t.Fatalf("reverse lookup found %+v, want the one work", out.ExternalIDs)
	}

	// An unknown id is a no-match (empty list), never an error.
	h.call("", "get_external_ids", `{"source":"tmdb","value":"does-not-exist"}`).structured(t, &out)
	if len(out.ExternalIDs) != 0 {
		t.Errorf("unknown id should return empty, got %+v", out.ExternalIDs)
	}

	// A lookup with no arguments, or with both a forward ref and a reverse pair,
	// is the caller's fault.
	if resp := h.call("", "get_external_ids", `{}`); resp.Body.Error == nil {
		t.Error("a lookup with no arguments should be refused")
	}
	if resp := h.call("", "get_external_ids",
		`{"work_id":"`+workID+`","source":"tmdb","value":"329865"}`); resp.Body.Error == nil {
		t.Error("both a forward ref and a reverse pair should be refused")
	}
}

// The central action, and the one that must work for content nothing has seen.
func TestWantContentForSomethingTheLibraryHasNeverSeen(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)

	var item struct {
		ID          string `json:"id"`
		WorkID      string `json:"work_id"`
		Monitor     bool   `json:"monitor"`
		Acquisition *struct {
			State string `json:"state"`
		} `json:"acquisition"`
	}
	h.call("", "want_content", `{
		"title":"The Conversation","content_type":"movie","year":1974,
		"quality_profile":"living-room"}`).structured(t, &item)

	if item.ID == "" || item.WorkID == "" {
		t.Fatalf("wanting unknown content produced %+v", item)
	}
	if !item.Monitor {
		t.Error("monitoring should default to true — wanting something and never " +
			"looking again is the surprising default")
	}
	// The acquisition state is created in the same transaction, through the
	// SAME intent the HTTP door uses. A want with no acquisition row is one
	// the reconciliation sweep cannot advance.
	if item.Acquisition == nil || item.Acquisition.State != "MISSING" {
		t.Fatalf("no acquisition state was created: %+v", item.Acquisition)
	}
}

// The profile is named the way a person names it, not by id.
func TestWantContentRefusesAnUnknownProfileByName(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	resp := h.call("", "want_content",
		`{"work_id":"`+workID+`","quality_profile":"nonexistent"}`)
	if resp.Body.Error == nil {
		t.Fatal("an unknown profile should be refused")
	}
	if resp.Body.Error.Code != -32602 {
		t.Errorf("code = %d, want -32602 (invalid params)", resp.Body.Error.Code)
	}
	if !strings.Contains(resp.Body.Error.Message, "nonexistent") {
		t.Errorf("the refusal should name what was not found; got %q",
			resp.Body.Error.Message)
	}
}

// §61: two wants over one target with different profiles are the point; the
// same profile twice is one want written twice. The conflict reaches the agent
// as its fault, not as an internal error — which is what resources.ClientFault
// exists to keep consistent across both doors.
func TestWantingTheSameThingTwiceIsTheCallersFault(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	h.wantOne("")

	resp := h.call("", "want_content",
		`{"work_id":"`+workID+`","quality_profile":"living-room"}`)
	if resp.Body.Error == nil {
		t.Fatal("a duplicate want should be refused")
	}
	if resp.Body.Error.Code != -32602 {
		t.Errorf("code = %d, want -32602 — a duplicate is the caller's mistake, "+
			"not ours", resp.Body.Error.Code)
	}
	if !strings.Contains(resp.Body.Error.Message, "different profile") {
		t.Errorf("the refusal should say how to want a second copy; got %q",
			resp.Body.Error.Message)
	}
}

func TestMonitorContent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	id := h.wantOne("")

	var item struct {
		Monitor bool `json:"monitor"`
	}
	h.call("", "monitor_content",
		`{"desired_item_id":"`+id+`","monitor":false}`).structured(t, &item)
	if item.Monitor {
		t.Error("monitoring was not turned off")
	}

	// Required rather than defaulted: "monitor_content" with no value is
	// ambiguous between on and off, and guessing is a change nobody asked for.
	resp := h.call("", "monitor_content", `{"desired_item_id":"`+id+`"}`)
	if resp.Body.Error == nil {
		t.Error("monitor_content with no value should be refused rather than guessed")
	}
}

func TestGetMissingContent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	id := h.wantOne("")

	var out struct {
		Count     int  `json:"count"`
		Truncated bool `json:"truncated"`
		Wants     []struct {
			DesiredItemID string `json:"desired_item_id"`
			Title         string `json:"title"`
			Profile       string `json:"quality_profile"`
			State         string `json:"state"`
		} `json:"wants"`
	}
	h.call("", "get_missing_content", "").structured(t, &out)

	if out.Count != 1 || out.Wants[0].DesiredItemID != id {
		t.Fatalf("missing content = %+v", out)
	}
	// The state distinguishes "nothing held" from "held but not good enough",
	// which have the same answer to "is this met" and need different action.
	if out.Wants[0].State != "MISSING" {
		t.Errorf("state = %q, want MISSING", out.Wants[0].State)
	}
	// The profile is named, not identified — an agent reporting this to a
	// person should be able to say "living-room" rather than a UUID.
	if out.Wants[0].Profile != "living-room" {
		t.Errorf("profile = %q, want the name", out.Wants[0].Profile)
	}
	if out.Truncated {
		t.Error("one row was reported as truncated")
	}
}

// A want narrower than its work says what it is for. A followed feed yields one
// item-scoped want per article and a followed series one per episode; under the
// work's title alone, forty of them read as forty copies of one want (a live
// node's Missing list was a column of "Hackaday"). The work's title is kept so a
// reader keyed on it is unchanged; the item's own name is added beside it.
func TestAWantNarrowerThanItsWorkNamesItsItem(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	h.exec(`INSERT INTO items (id, work_id, item_key, title, published_at, attributes, created_at, updated_at) VALUES
		('it-titled', ?, 'ep-1', 'The First Article', NULL, '{}', ?, ?),
		('it-bare', ?, 'ep-2', '', NULL, '{}', ?, ?)`,
		workID, stamp, stamp, workID, stamp, stamp)
	h.exec(`INSERT INTO desired_items
		(id, scope, work_id, edition_id, item_id, quality_profile_id, monitor, reason, created_at, updated_at) VALUES
		('di-titled', 'item', ?, NULL, 'it-titled', ?, 1, '', ?, ?),
		('di-bare',   'item', ?, NULL, 'it-bare',   ?, 1, '', ?, ?)`,
		workID, profileID, stamp, stamp, workID, profileID, stamp, stamp)
	whole := h.wantOne("")

	var out struct {
		Wants []struct {
			DesiredItemID string `json:"desired_item_id"`
			Title         string `json:"title"`
			Scope         string `json:"scope"`
			Item          string `json:"item"`
			Edition       string `json:"edition"`
		} `json:"wants"`
	}
	h.call("", "get_missing_content", "").structured(t, &out)

	byID := map[string]struct {
		Title, Scope, Item, Edition string
	}{}
	for _, w := range out.Wants {
		byID[w.DesiredItemID] = struct{ Title, Scope, Item, Edition string }{w.Title, w.Scope, w.Item, w.Edition}
	}
	if got := byID["di-titled"]; got.Scope != "item" || got.Item != "The First Article" || got.Title == "" {
		t.Errorf("titled item want = %+v, want scope item named by its title under the work's title", got)
	}
	// A feed that gave the item no title still gave it a key; that beats nothing.
	if got := byID["di-bare"]; got.Scope != "item" || got.Item != "ep-2" {
		t.Errorf("untitled item want = %+v, want its item_key as the name", got)
	}
	if got := byID[whole]; got.Scope != "work" || got.Item != "" || got.Edition != "" {
		t.Errorf("work-scoped want = %+v, want scope work and no narrower name", got)
	}
}

// The flagship. The reasons come back with their stable rule codes intact.
func TestExplainReleaseReturnsReasonsNotAVerdict(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)

	var out struct {
		QualityProfile string `json:"quality_profile"`
		Selected       string `json:"selected"`
		Ranked         []struct {
			ID       string `json:"id"`
			Accepted bool   `json:"accepted"`
			Score    int    `json:"score"`
			Terminal bool   `json:"terminal"`
			Reasons  []struct {
				Rule    string `json:"rule"`
				Section string `json:"section"`
				Result  string `json:"result"`
				Detail  string `json:"detail"`
			} `json:"reasons"`
			RejectedBy []struct {
				Rule string `json:"rule"`
			} `json:"rejected_by"`
		} `json:"ranked"`
	}
	h.call("", "explain_release", `{"quality_profile":"living-room","releases":[
		{"id":"good","attributes":{"resolution":2160,"video_codec":"hevc"}},
		{"id":"small","attributes":{"resolution":480,"video_codec":"hevc"}}
	]}`).structured(t, &out)

	if len(out.Ranked) != 2 {
		t.Fatalf("%d results for 2 releases", len(out.Ranked))
	}
	if out.Selected != "good" {
		t.Errorf("selected = %q, want good", out.Selected)
	}

	best := out.Ranked[0]
	if !best.Accepted || best.Score != 20 || !best.Terminal {
		t.Errorf("best = %+v", best)
	}
	// Stable rule codes, in the profile's own order — not prose, and not
	// summarised. A client branching on prose breaks when the prose improves.
	if len(best.Reasons) != 3 {
		t.Fatalf("%d reasons for a 3-rule profile", len(best.Reasons))
	}
	for _, r := range best.Reasons {
		if !strings.Contains(r.Rule, ".") {
			t.Errorf("rule %q is not a stable <attribute>.<op> code", r.Rule)
		}
		if r.Detail == "" {
			t.Errorf("%s has a result and no explanation", r.Rule)
		}
	}

	worst := out.Ranked[1]
	if worst.Accepted {
		t.Error("a 480p release should fail a 1080p gate")
	}
	if len(worst.RejectedBy) == 0 || worst.RejectedBy[0].Rule != "resolution.gte" {
		t.Errorf("the rejection should name the gate: %+v", worst.RejectedBy)
	}
}

// An attribute left OUT is undetermined, not false. That is a different answer
// from a wrong one and sends a person somewhere different.
func TestExplainReleaseReportsUndeterminedRatherThanGuessing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)

	var out struct {
		Ranked []struct {
			Accepted bool `json:"accepted"`
			Reasons  []struct {
				Rule   string `json:"rule"`
				Result string `json:"result"`
				Detail string `json:"detail"`
			} `json:"reasons"`
		} `json:"ranked"`
	}
	// No resolution at all.
	h.call("", "explain_release", `{"quality_profile":"living-room","releases":[
		{"id":"unmeasured","attributes":{"video_codec":"hevc"}}]}`).structured(t, &out)

	if out.Ranked[0].Accepted {
		t.Error("a gate that cannot be shown to hold must not pass")
	}
	var found bool
	for _, r := range out.Ranked[0].Reasons {
		if r.Rule == "resolution.gte" {
			found = true
			if r.Result != "undetermined" {
				t.Errorf("result = %q, want undetermined", r.Result)
			}
			if !strings.Contains(r.Detail, "could not determine") {
				t.Errorf("detail = %q", r.Detail)
			}
		}
	}
	if !found {
		t.Error("no reason for the undetermined gate")
	}
}

// explain_release reproduces a ROM search's region ranking (ADR-0121 §5): a
// region is supplied as the list a dump's name tags, and a multi-region dump
// scores as its best region.
func TestExplainReleaseRanksROMRegions(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	for _, p := range policy.Defaults() {
		if p.Name != "rom-indexed" {
			continue
		}
		enc := func(rules []policy.Rule) string {
			raw, err := json.Marshal(rules)
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}
		h.exec(`INSERT INTO quality_profiles
			(id, name, description, accept, prefer, terminal, seeded, created_at, updated_at)
			VALUES ('01990000-0000-7000-8000-0000000000r1', ?, ?, ?, ?, ?, 1, ?, ?)`,
			p.Name, p.Description, enc(p.Accept), enc(p.Prefer), enc(p.Terminal), stamp, stamp)
	}

	var out struct {
		Ranked []struct {
			ID    string `json:"id"`
			Score int    `json:"score"`
		} `json:"ranked"`
	}
	h.call("", "explain_release", `{"quality_profile":"rom-indexed","releases":[
		{"id":"jp","attributes":{"size_bytes":1,"region":["japan"]}},
		{"id":"eu","attributes":{"size_bytes":1,"region":"europe"}},
		{"id":"world","attributes":{"size_bytes":1,"region":["world"]}},
		{"id":"usa-eu","attributes":{"size_bytes":1,"region":["USA","Europe"]}}]}`).structured(t, &out)

	scores := map[string]int{}
	for _, r := range out.Ranked {
		scores[r.ID] = r.Score
	}
	if scores["usa-eu"] != 30 || scores["world"] != 20 || scores["eu"] != 10 || scores["jp"] != 0 {
		t.Errorf("scores %v, want usa-eu 30, world 20, eu 10, jp 0", scores)
	}
}

// explain_release takes a release's audio languages as the set a search records
// (#888): a Hindi-and-English release earns the English bonus and the dub
// penalty together, and a single name is a set of one.
func TestExplainReleaseTakesLanguageAsASet(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	h.exec(`INSERT INTO quality_profiles
		(id, name, description, accept, prefer, terminal, seeded, created_at, updated_at)
		VALUES ('01990000-0000-7000-8000-0000000000l1', 'lang', '', '[]',
		'[{"attribute":"language","op":"eq","value":"en","weight":50},
		  {"attribute":"language","op":"in","value":["hi","it"],"weight":-100}]',
		'[]', 0, ?, ?)`, stamp, stamp)

	var out struct {
		Ranked []struct {
			ID    string `json:"id"`
			Score int    `json:"score"`
		} `json:"ranked"`
	}
	h.call("", "explain_release", `{"quality_profile":"lang","releases":[
		{"id":"hi-en","attributes":{"language":["hi","en"]}},
		{"id":"en","attributes":{"language":"en"}},
		{"id":"und","attributes":{}}]}`).structured(t, &out)

	scores := map[string]int{}
	var order []string
	for _, r := range out.Ranked {
		scores[r.ID] = r.Score
		order = append(order, r.ID)
	}
	if scores["en"] != 50 || scores["und"] != 0 || scores["hi-en"] != -50 {
		t.Errorf("scores %v, want en 50, und 0, hi-en -50", scores)
	}
	if strings.Join(order, ",") != "en,und,hi-en" {
		t.Errorf("ranking %v, want en, und, hi-en", order)
	}
}

// A misspelled attribute is refused rather than silently scored against
// nothing, which would produce an explanation that looks right.
func TestExplainReleaseRefusesAnUnknownAttribute(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	resp := h.call("", "explain_release", `{"quality_profile":"living-room","releases":[
		{"id":"x","attributes":{"bitrate":5000}}]}`)
	if resp.Body.Error == nil {
		t.Fatal("an unknown attribute should be refused")
	}
	if !strings.Contains(resp.Body.Error.Message, "no attribute called") {
		t.Errorf("message = %q", resp.Body.Error.Message)
	}
}

// Nothing acceptable means nothing selected. An agent reading ranked[0] as
// "the answer" would otherwise recommend acquiring something the profile
// refuses.
func TestExplainReleaseSelectsNothingWhenNothingIsAcceptable(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	var out struct {
		Selected string `json:"selected"`
		Ranked   []struct {
			Accepted bool `json:"accepted"`
		} `json:"ranked"`
	}
	h.call("", "explain_release", `{"quality_profile":"living-room","releases":[
		{"id":"a","attributes":{"resolution":480}},
		{"id":"b","attributes":{"resolution":720}}]}`).structured(t, &out)

	if out.Selected != "" {
		t.Errorf("selected = %q when nothing was acceptable", out.Selected)
	}
	for _, r := range out.Ranked {
		if r.Accepted {
			t.Error("a release below the gate was accepted")
		}
	}
}

func TestGetContentSatisfaction(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	id := h.wantOne("")

	var out struct {
		State   string `json:"state"`
		Content struct {
			Satisfaction string `json:"satisfaction"`
			Assets       []any  `json:"assets"`
		} `json:"content"`
		Placement struct {
			Satisfaction string `json:"satisfaction"`
			Unproven     bool   `json:"unproven"`
		} `json:"placement"`
		Upgrade struct {
			Eligible bool   `json:"eligible"`
			Status   string `json:"status"`
		} `json:"upgrade"`
	}
	h.call("", "get_content_satisfaction",
		`{"desired_item_id":"`+id+`"}`).structured(t, &out)

	if out.State != "MISSING" {
		t.Errorf("state = %q, want MISSING", out.State)
	}
	if out.Content.Satisfaction != "not_satisfied" {
		t.Errorf("content = %q", out.Content.Satisfaction)
	}
	// §56's two axes are both answered, and the placement one says plainly
	// that this harness is a fabric of one peer — where placement is satisfied
	// the moment content is, and `converging` is unreachable. See
	// TestSatisfactionUnprovenIsComputedFromTheTargetSet for the other half:
	// the same field is false once a second Full Peer exists.
	if !out.Placement.Unproven {
		t.Error("a single-peer harness should report placement unproven (ADR-0027)")
	}
	// §60's question is a third one: a want can be satisfied and still
	// improvable.
	if out.Upgrade.Status == "" {
		t.Error("the upgrade question was not answered")
	}
}

func TestGetPeerStatus(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	var out struct {
		Count int    `json:"count"`
		Note  string `json:"note"`
		Peers []struct {
			Name   string `json:"name"`
			IsSelf bool   `json:"is_self"`
		} `json:"peers"`
	}
	h.call("", "get_peer_status", "").structured(t, &out)

	if out.Count != 1 || !out.Peers[0].IsSelf {
		t.Fatalf("peers = %+v", out)
	}
	// An agent seeing one peer would otherwise reasonably report a replication
	// problem that does not exist — which stayed true after Milestone 4, since
	// most deployments are one machine.
	if !strings.Contains(out.Note, "not a symptom") {
		t.Error("the reply should say that a single peer is a deployment choice, not a symptom")
	}
}

func TestGetReplicaStatus(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	var out struct {
		Count    int `json:"count"`
		Replicas []struct {
			State  string `json:"state"`
			Counts bool   `json:"counts_for_placement"`
		} `json:"replicas"`
	}
	h.call("", "get_replica_status", `{"blob_hash":"`+blobHash+`"}`).structured(t, &out)

	if out.Count != 1 || !out.Replicas[0].Counts {
		t.Fatalf("replicas = %+v", out)
	}

	// A copy that is not verified is bytes somewhere, and NOT a replica for
	// the question §56 asks.
	h.exec(`UPDATE replicas SET state = 'corrupt' WHERE blob_hash = ?`, blobHash)
	h.call("", "get_replica_status", `{"blob_hash":"`+blobHash+`"}`).structured(t, &out)
	if out.Replicas[0].Counts {
		t.Error("a corrupt replica was counted for placement")
	}
}

// A blob no hold op names answers exactly as before peer-pull existed: no
// peer_pull key at all. A blob a hold names reports its outcome beside the
// replicas (ADR-0119 amendment, #833).
func TestGetReplicaStatusReportsHoldsOnlyWhenThereAreSome(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	var raw json.RawMessage
	h.call("", "get_replica_status", `{"blob_hash":"`+blobHash+`"}`).structured(t, &raw)
	if strings.Contains(string(raw), "peer_pull") {
		t.Fatalf("a blob with no hold op grew a peer_pull key: %s", raw)
	}

	h.exec(`INSERT INTO catalog_ops (op_hash, content_type, work_key, op, signer, prev, iat, token, received_at)
		VALUES ('sha256:hold', 'rom', 'rom:snes:x', 'hold', 'ed25519:x', '[]', ?, 'tok', ?)`, stamp, stamp)
	h.exec(`INSERT INTO libraries (id, name, content_type, created_at) VALUES ('lib-roms', 'roms', 'rom', ?)`, stamp)
	h.exec(`INSERT INTO catalog_hold_applications (op_hash, blob_hash, library_id, outcome, detail, applied_at)
		VALUES ('sha256:hold', ?, 'lib-roms', 'held', 'from site north; recorded in library roms', ?)`, blobHash, stamp)
	var out struct {
		Holds []struct {
			OpHash  string `json:"op_hash"`
			Outcome string `json:"outcome"`
			Library string `json:"library"`
		} `json:"peer_pull"`
	}
	h.call("", "get_replica_status", `{"blob_hash":"`+blobHash+`"}`).structured(t, &out)
	if len(out.Holds) != 1 || out.Holds[0].Outcome != "held" || out.Holds[0].Library != "roms" {
		t.Fatalf("peer_pull = %+v, want the one hold, held in roms", out.Holds)
	}
}

func TestVerifyBlobQueuesRatherThanRuns(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)

	var out struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	h.call("", "verify_blob", `{"blob_hash":"`+blobHash+`"}`).structured(t, &out)

	if out.JobID == "" || out.Status != "queued" {
		t.Fatalf("verify = %+v", out)
	}
	// Said plainly, because an agent that read this as "verified" would report
	// a clean bill of health nobody has established.
	if !strings.Contains(out.Note, "job") {
		t.Error("the reply should say the answer arrives on the job, not here")
	}

	// A mistyped hash is caught now rather than by a job that fails minutes
	// later somewhere the agent is not watching.
	resp := h.call("", "verify_blob", `{"blob_hash":"blake3:nope"}`)
	if resp.Body.Error == nil {
		t.Error("an unknown blob should be refused at call time")
	}
}

// An agent that misspelled an argument finds out, rather than getting a
// cheerful empty result it cannot learn from.
func TestUnknownArgumentsAreRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	resp := h.call("", "search_content", `{"quury":"arrival"}`)
	if resp.Body.Error == nil {
		t.Fatal("a misspelled argument should be refused")
	}
	if resp.Body.Error.Code != -32602 {
		t.Errorf("code = %d, want -32602", resp.Body.Error.Code)
	}
}

// Every tool result carries BOTH a text block every client can render and the
// structured value, so an agent gets prose it can quote and a shape it can
// branch on rather than having to parse the prose.
func TestResultsCarryTextAndStructure(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	resp := h.call("", "get_peer_status", "")

	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(resp.Body.Result, &envelope); err != nil {
		t.Fatalf("result is not an MCP envelope: %s", resp.Body.Result)
	}
	if len(envelope.Content) == 0 || envelope.Content[0].Type != "text" {
		t.Fatalf("no text block: %+v", envelope.Content)
	}
	if len(envelope.Structured) == 0 {
		t.Fatal("no structuredContent")
	}
	// The two describe the same thing.
	if !strings.Contains(envelope.Content[0].Text, "peer-a") {
		t.Error("the text block does not carry the answer")
	}
}

func TestWantContentRecordingKeepsStructuredIdentity(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	var item struct {
		ID          string `json:"id"`
		WorkID      string `json:"work_id"`
		Acquisition *struct {
			State string `json:"state"`
		} `json:"acquisition"`
	}
	h.call("", "want_content", `{"title":"Jump","content_type":"music","artist":"Van Halen","recording_id":"11111111-1111-4111-8111-111111111111","quality_profile":"living-room"}`).structured(t, &item)
	if item.ID == "" || item.WorkID == "" || item.Acquisition == nil || item.Acquisition.State != "MISSING" {
		t.Fatalf("recording want = %+v", item)
	}
}

func TestWantContentComicIssueKeepsStructuredIdentity(t *testing.T) {
	h := newHarness(t, false)
	var item struct {
		ID     string `json:"id"`
		WorkID string `json:"work_id"`
	}
	h.call("", "want_content", `{"title":"Alien #1","content_type":"book","year":2021,"comic_issue":{"series":"Alien","number":1,"year":2021},"quality_profile":"living-room"}`).structured(t, &item)
	if item.ID == "" || item.WorkID == "" {
		t.Fatalf("missing comic want: %+v", item)
	}
	var key, attrs string
	if err := h.db.Reader().QueryRow(`SELECT work_key,attributes FROM works WHERE id=?`, item.WorkID).Scan(&key, &attrs); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "comic-issue:") || !strings.Contains(attrs, `"comic_issue"`) {
		t.Fatalf("missing typed identity: %q %q", key, attrs)
	}
}

func TestWantContentRejectsRecordingIdentityWithWorkID(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	response := h.call("", "want_content", `{"work_id":"w1","artist":"Van Halen","recording_id":"11111111-1111-4111-8111-111111111111","quality_profile":"living-room"}`)
	if response.Body.Error == nil || response.Body.Error.Code != -32602 {
		t.Fatalf("expected invalid params, got %+v", response.Body.Error)
	}
}

func TestMissingContentShowsRepairHold(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	id := h.wantOne("")
	h.exec(`INSERT INTO acquisition_repair_holds(desired_item_id,detail,created_at) VALUES(?, 'local repair needed', '2026-01-01T00:00:00Z')`, id)
	var out struct {
		Wants []struct {
			ID           string `json:"desired_item_id"`
			RepairHeld   bool   `json:"repair_held"`
			RepairDetail string `json:"repair_detail"`
		} `json:"wants"`
	}
	h.call("", "get_missing_content", "").structured(t, &out)
	if len(out.Wants) != 1 || !out.Wants[0].RepairHeld || out.Wants[0].RepairDetail != "local repair needed" {
		t.Fatalf("repair status missing: %+v", out)
	}
}

func TestReingestAcquisitionReleasesRepairHold(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	id := h.wantOne("")
	h.exec(`INSERT INTO acquisitions(id,desired_item_id,provider,external_id,created_at,updated_at,last_seen_at) VALUES('transfer-test',?,'client','x','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, id)
	h.exec(`INSERT INTO acquisition_repair_holds(desired_item_id,detail,created_at) VALUES(?, 'repair needed', '2026-01-01T00:00:00Z')`, id)
	var out struct {
		Status string `json:"status"`
	}
	h.call("", "reingest_acquisition", `{"desired_item_id":"`+id+`"}`).structured(t, &out)
	if out.Status != "queued" {
		t.Fatalf("unexpected result: %+v", out)
	}
	var held int
	var phase string
	if err := h.db.Reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM acquisition_repair_holds WHERE desired_item_id=?),phase FROM acquisition_state WHERE desired_item_id=?`, id, id).Scan(&held, &phase); err != nil {
		t.Fatal(err)
	}
	if held != 0 || phase != "verifying" {
		t.Fatalf("hold=%d phase=%s", held, phase)
	}
}

func TestAcquireReleaseRefusesRepairHoldWithActionableError(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	id := h.wantOne("")
	h.exec(`INSERT INTO acquisition_repair_holds(desired_item_id,detail,created_at) VALUES(?, 'repair needed', '2026-01-01T00:00:00Z')`, id)
	resp := h.call("", "acquire_release", `{"desired_item_id":"`+id+`","candidate_id":"candidate"}`)
	if resp.Body.Error == nil {
		t.Fatal("expected actionable refusal")
	}
	if resp.Body.Error.Code != -32602 || !strings.Contains(resp.Body.Error.Message, "local storage repair") || !strings.Contains(resp.Body.Error.Message, "reingest") {
		t.Fatalf("unexpected refusal: %+v", resp.Body.Error)
	}
}
