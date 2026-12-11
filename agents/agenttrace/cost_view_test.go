/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestCostViewPricesOneHourCacheWrites checks that every cache-write term
// applies the 1h TTL multiplier, and that every Claude price row keeps the 5m
// write at 1.25x input, so 1.6x the 5m rate is the 2x-input 1h rate.
func TestCostViewPricesOneHourCacheWrites(t *testing.T) {
	sql := readCostView(t)

	const oneHour = "IF(STARTS_WITH(m.pricing_model, 'claude-') AND turn.cache_ttl_seconds >= 3600, 1.6, 1) *"
	writeTerms := strings.Count(sql, "p_std.cache_creation_price)")
	if writeTerms == 0 {
		t.Fatal("cost view has no p_std.cache_creation_price terms; update this test to the view's shape")
	}
	if got := strings.Count(sql, oneHour); got != writeTerms {
		t.Errorf("cache-write terms with the 1h TTL multiplier: got = %d, want = %d (one per cache-write term)", got, writeTerms)
	}

	var claudeRows int
	for _, f := range structRows(sql) {
		if len(f) == 0 || !strings.HasPrefix(f[0], "'claude-") {
			continue
		}
		claudeRows++
		// pricing_model, pricing_tier, pricing_provider, input_price,
		// output_price, cache_read_price, cache_creation_price.
		if len(f) != 7 {
			t.Errorf("Claude price row %v: got %d fields, want 7", f, len(f))
			continue
		}
		input, err := strconv.ParseFloat(f[3], 64)
		if err != nil {
			t.Fatalf("%s %s input price %q: %v", f[0], f[1], f[3], err)
		}
		write, err := strconv.ParseFloat(f[6], 64)
		if err != nil {
			t.Fatalf("%s %s cache write price %q: %v", f[0], f[1], f[6], err)
		}
		if ratio := write / input; ratio < 1.2499 || ratio > 1.2501 {
			t.Errorf("%s %s %s: 5m cache write = %gx input, want = 1.25x", f[0], f[1], f[2], ratio)
		}
	}
	if claudeRows == 0 {
		t.Fatal("cost view has no Claude price rows; update this test to the view's shape")
	}
}

// TestCostViewPricesGeminiCacheWrites checks that every Gemini 2 and 3 price
// row bills an explicit cache write at its input rate, as Vertex does. A
// Gemini 4 row bills writes at 1.25x input, or at zero when the price list
// gives the model no cache-write rate.
func TestCostViewPricesGeminiCacheWrites(t *testing.T) {
	sql := readCostView(t)

	var geminiRows int
	for _, f := range structRows(sql) {
		if len(f) == 0 || !strings.HasPrefix(f[0], "'gemini-") {
			continue
		}
		geminiRows++
		if len(f) != 7 {
			t.Errorf("Gemini price row %v: got %d fields, want 7", f, len(f))
			continue
		}

		input, err := strconv.ParseFloat(f[3], 64)
		if err != nil {
			t.Fatalf("%s %s input price %q: %v", f[0], f[1], f[3], err)
		}
		write, err := strconv.ParseFloat(f[6], 64)
		if err != nil {
			t.Fatalf("%s %s cache write price %q: %v", f[0], f[1], f[6], err)
		}

		want := 1.0
		if strings.HasPrefix(f[0], "'gemini-4-") {
			if write == 0 {
				continue
			}
			want = 1.25
		}
		if ratio := write / input; ratio < want-0.0001 || ratio > want+0.0001 {
			t.Errorf("%s %s: cache write = %gx input, want = %gx", f[0], f[1], ratio, want)
		}
	}
	if geminiRows == 0 {
		t.Fatal("cost view has no Gemini price rows; update this test to the view's shape")
	}
}

// structRows returns the top-level fields of every STRUCT(...) literal in
// sql, with comments and `AS name` aliases removed, so the long form
// that names the columns parses the same as the short rows after it.
func structRows(sql string) [][]string {
	lines := strings.Split(sql, "\n")
	for i, line := range lines {
		lines[i], _, _ = strings.Cut(line, "--")
	}
	sql = strings.Join(lines, "\n")

	var rows [][]string
	for _, body := range strings.Split(sql, "STRUCT(")[1:] {
		var fields []string
		depth, start := 0, 0
	scan:
		for i := range len(body) {
			switch body[i] {
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
					continue
				}
				fields = append(fields, body[start:i])
				break scan
			case ',':
				if depth == 0 {
					fields = append(fields, body[start:i])
					start = i + 1
				}
			}
		}
		for i, f := range fields {
			f = strings.Join(strings.Fields(f), " ")
			// The alias follows the last " AS "; CAST(x AS T) has no alias after it.
			if j := strings.LastIndex(f, " AS "); j >= 0 && !strings.Contains(f[j:], ")") {
				f = f[:j]
			}
			fields[i] = f
		}
		rows = append(rows, fields)
	}
	return rows
}

// TestCostViewPricesCachedTokensOnce pins the cost view to the token
// contracts of googleexecutor and responsesexecutor: Gemini and GPT
// input_tokens include the cached tokens also recorded as cache_read_tokens,
// and GPT input_tokens include the written tokens also recorded as
// cache_creation_tokens. Every input-price term must subtract them for those
// rows, or they bill twice.
func TestCostViewPricesCachedTokensOnce(t *testing.T) {
	sql := readCostView(t)

	const billableInput = "GREATEST(COALESCE(turn.input_tokens, 0)\n" +
		"        - IF(STARTS_WITH(m.pricing_model, 'gemini-') OR STARTS_WITH(m.pricing_model, 'gpt-'), COALESCE(turn.cache_read_tokens, 0), 0)\n" +
		"        - IF(STARTS_WITH(m.pricing_model, 'gpt-'), COALESCE(turn.cache_creation_tokens, 0), 0), 0) *"
	inputTerms := strings.Count(sql, "p_std.input_price)")
	if inputTerms == 0 {
		t.Fatal("cost view has no p_std.input_price terms; update this test to the view's shape")
	}
	if got := strings.Count(sql, billableInput); got != inputTerms {
		t.Errorf("input-price terms that exclude cached and written tokens: got = %d, want = %d (one per input-price term)", got, inputTerms)
	}
}

// TestCostViewAppliesGPTLongContextToEveryTerm checks that every tier
// predicate moves GPT calls above 272K input tokens to the Large Context
// rates, so input, output and cache costs switch tiers together.
func TestCostViewAppliesGPTLongContextToEveryTerm(t *testing.T) {
	sql := readCostView(t)

	const gptTier = "OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)"
	tierTerms := strings.Count(sql, "p_large.")
	if tierTerms == 0 {
		t.Fatal("cost view has no p_large terms; update this test to the view's shape")
	}
	if got := strings.Count(sql, gptTier); got != tierTerms {
		t.Errorf("tier predicates with the GPT 272K rule: got = %d, want = %d (one per Large Context term)", got, tierTerms)
	}
}

// TestCostViewTiersEachOperationOnItsOwnSize checks the Large Context
// condition of every cost term. Claude Sonnet 4.5 is billed on the whole
// prompt, so every term sums its input, cache read and cache write tokens.
// Vertex bills a Gemini cache write as an operation of its own, so the
// cache-write terms take the Gemini tier from cache_creation_tokens, and the
// other terms take it from input_tokens.
func TestCostViewTiersEachOperationOnItsOwnSize(t *testing.T) {
	const (
		sonnetPrompt = "(m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0) + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)"
		geminiInput  = "(turn.input_tokens > 200000 AND m.pricing_model IN ( 'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7' ))"
		geminiWrite  = "(turn.cache_creation_tokens > 200000 AND m.pricing_model IN ( 'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview' ))"
		grokInput    = "(turn.input_tokens > 200000 AND m.pricing_model = 'grok-4.7')"
	)

	sql := readCostView(t)
	predicates := tierPredicates(sql)

	var total int
	for _, conds := range predicates {
		total += len(conds)
	}
	if want := strings.Count(sql, "p_large."); total != want {
		t.Fatalf("tier predicates found: got = %d, want = %d (one per Large Context term); update this test to the view's shape", total, want)
	}

	for _, tt := range []struct {
		column  string
		want    []string
		notWant []string
	}{
		{column: "input_price", want: []string{sonnetPrompt, geminiInput}, notWant: []string{geminiWrite}},
		{column: "output_price", want: []string{sonnetPrompt, geminiInput}, notWant: []string{geminiWrite}},
		{column: "cache_read_price", want: []string{sonnetPrompt, geminiInput}, notWant: []string{geminiWrite}},
		{column: "cache_creation_price", want: []string{sonnetPrompt, geminiWrite, grokInput}, notWant: []string{geminiInput}},
	} {
		t.Run(tt.column, func(t *testing.T) {
			conds := predicates[tt.column]
			if len(conds) == 0 {
				t.Fatalf("cost view has no p_large.%s term", tt.column)
			}
			for i, cond := range conds {
				for _, want := range tt.want {
					if !strings.Contains(cond, want) {
						t.Errorf("p_large.%s predicate %d: missing %s\ngot: %s", tt.column, i, want, cond)
					}
				}
				for _, notWant := range tt.notWant {
					if strings.Contains(cond, notWant) {
						t.Errorf("p_large.%s predicate %d: unexpected %s\ngot: %s", tt.column, i, notWant, cond)
					}
				}
			}
		})
	}
}

// tierPredicates returns the condition of every Large Context IF in sql,
// keyed by the p_large price column of the IF, with runs of whitespace
// collapsed to one space.
func tierPredicates(sql string) map[string][]string {
	predicates := make(map[string][]string)
	for _, term := range strings.Split(sql, "IF((")[1:] {
		cond, rest, ok := strings.Cut(term, "p_large.")
		if !ok {
			continue
		}
		column, _, _ := strings.Cut(rest, ",")
		cond = strings.TrimSuffix(strings.Join(strings.Fields(cond), " "), ",")
		predicates[column] = append(predicates[column], "("+cond)
	}
	return predicates
}

// caseArm matches one model arm of the view's CASE: the RE2 pattern and the
// pricing model it selects.
var caseArm = regexp.MustCompile(`REGEXP_CONTAINS\(LOWER\(IFNULL\(a\.model_for_pricing, ''\)\), r'([^']+)'\)\s+THEN '([^']+)'`)

// TestCostViewResolvesModelIDs runs the view's CASE arms, in order, over
// model IDs as traces record them, and checks that each resolves to the
// expected pricing model and that the model has a Standard price row.
// BigQuery and Go both use RE2, so the patterns behave the same here.
func TestCostViewResolvesModelIDs(t *testing.T) {
	sql := readCostView(t)

	type arm struct {
		re    *regexp.Regexp
		model string
	}
	var arms []arm
	for _, m := range caseArm.FindAllStringSubmatch(sql, -1) {
		arms = append(arms, arm{re: regexp.MustCompile(m[1]), model: m[2]})
	}
	if len(arms) == 0 {
		t.Fatal("cost view has no model CASE arms; update this test to the view's shape")
	}
	standard := standardModels(sql)

	resolve := func(id string) string {
		id = strings.ToLower(id)
		for _, a := range arms {
			if a.re.MatchString(id) {
				return a.model
			}
		}
		return ""
	}

	for _, test := range []struct {
		id   string
		want string
	}{
		{id: "gemini-3.8-flash", want: "gemini-3.8-flash"},
		{id: "gemini-4-hydrogen", want: "gemini-4-hydrogen"},
		{id: "google/gemini-4-hydrogen", want: "gemini-4-hydrogen"},
		{id: "gemini-4-neon", want: "gemini-4-neon"},
		{id: "Gemini-4-Neon@default", want: "gemini-4-neon"},
		{id: "gemini-4-neon-cyber-permissive", want: "gemini-4-neon"},
		{id: "gemini-4-argon", want: "gemini-4-argon"},
		{id: "gemini-4-argon-cyber-permissive", want: "gemini-4-argon"},
		{id: "gemini-4-carbon", want: "gemini-4-carbon"},
		{id: "gemini-4-carbon-cyber-permissive", want: "gemini-4-carbon"},
		{id: "claude-sonnet-5-5@default", want: "claude-sonnet-5-5"},
		{id: "claude-fable-5", want: "claude-fable-5"},
		{id: "claude-fable-5-1", want: "claude-fable-5-1"},
		{id: "claude-fable-5-2", want: "claude-fable-5-2"},
		{id: "claude-fable-5-2@default", want: "claude-fable-5-2"},
		{id: "anthropic/claude-fable-5-2@default", want: "claude-fable-5-2"},
		{id: "claude-mythos-5-1", want: "claude-mythos-5-1"},
		{id: "claude-mythos-5-2", want: "claude-mythos-5-2"},
		// An experimental or unlisted ID has no list price, so it stays NULL
		// rather than borrowing a near name's rates.
		{id: "gemini-4-neon-exp", want: ""},
		{id: "gemini-4-ultra", want: ""},
		// A model with no row of its own stays NULL rather than matching a
		// neighbouring version's row.
		{id: "claude-mythos-5", want: ""},
	} {
		t.Run(test.id, func(t *testing.T) {
			got := resolve(test.id)
			if got != test.want {
				t.Errorf("pricing model: got = %q, want = %q", got, test.want)
			}
			if got == "" {
				return
			}
			if _, ok := standard[got]; !ok {
				t.Errorf("pricing model %q has no Standard price row", got)
			}
		})
	}
}

// TestCostViewPricesEveryMatchedModel checks that every pricing model a CASE
// arm selects has a Standard price row, so a new arm cannot leave its traces
// unpriced.
func TestCostViewPricesEveryMatchedModel(t *testing.T) {
	sql := readCostView(t)

	standard := standardModels(sql)
	arms := caseArm.FindAllStringSubmatch(sql, -1)
	if len(arms) == 0 {
		t.Fatal("cost view has no model CASE arms; update this test to the view's shape")
	}
	for _, m := range arms {
		if _, ok := standard[m[2]]; !ok {
			t.Errorf("CASE arm %q selects %q, which has no Standard price row", m[1], m[2])
		}
	}
}

// standardModels returns the pricing models that have a Standard price row.
func standardModels(sql string) map[string]struct{} {
	models := make(map[string]struct{})
	for _, f := range structRows(sql) {
		if len(f) == 7 && f[1] == "'Standard'" {
			models[strings.Trim(f[0], "'")] = struct{}{}
		}
	}
	return models
}

func readCostView(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("cost-view/iac/sql/agent_trace_costs.sql")
	if err != nil {
		t.Fatalf("read cost view: %v", err)
	}
	return string(raw)
}
