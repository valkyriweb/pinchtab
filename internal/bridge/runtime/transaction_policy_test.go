package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pinchtab/pinchtab/internal/config"
)

func testTransactionPolicy() config.TransactionPolicyConfig {
	return config.TransactionPolicyConfig{Enabled: true, Hosts: []string{"supplier.example"}, DenyRules: []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/checkout"}}, AllowRules: []config.TransactionPolicyRule{{Method: "POST", PathPrefix: "/cart"}, {Method: "POST", PathPrefix: "/", QueryParam: "wc-ajax", QueryValue: "add_to_cart"}}}
}

func TestCompileTransactionPolicyPriorityMethodsAndTrailingDot(t *testing.T) {
	manifest, rules, err := compileTransactionPolicy(testTransactionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if manifest.ManifestVersion != 3 || len(manifest.HostPermissions) != 4 {
		t.Fatalf("manifest = %#v", manifest)
	}
	// One rule per authored rule per host, plus one default block per host.
	// Denies are a single encoding-tolerant regex, not one variant per
	// encodable character; see TestDenyRuleCountDoesNotScaleWithPathLength.
	if len(rules) != 4 {
		t.Fatalf("rule count = %d", len(rules))
	}
	denies, allows, defaults := rulesAtPriority(rules, 3), rulesAtPriority(rules, 2), rulesAtPriority(rules, 1)
	if len(denies) != 1 || len(allows) != 2 || len(defaults) != 1 || denies[0].Action.Type != "block" || allows[0].Action.Type != "allow" {
		t.Fatalf("priorities/actions = %#v", rules)
	}
	if got := strings.Join(defaults[0].Condition.ExcludedRequestMethods, ","); got != "get,head,options" {
		t.Fatalf("default methods = %v", got)
	}
	for _, group := range [][]dnrRule{denies, defaults} {
		if !anyRuleMatches(group, "https://supplier.example./checkout") {
			t.Fatalf("trailing-dot URL bypasses priority %d rules", group[0].Priority)
		}
	}
}

func TestDenyRegexCoversChromeEncodedPathForms(t *testing.T) {
	_, rules, err := compileTransactionPolicy(testTransactionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	denies := rulesAtPriority(rules, 3)
	for _, url := range []string{
		"https://supplier.example/checkout",
		"https://user:password@supplier.example/checkout", // trufflehog:ignore made-up login, reserved example domain
		"https://supplier.example/chec%6bout",
		"https://supplier.example/%2Fcheckout",
		"https://supplier.example./chec%6bout",
		// Multiple encoded characters at once. The previous per-position
		// scheme emitted one variant per character and encoded exactly one
		// of them, so these forms bypassed every deny rule it produced.
		"https://supplier.example/%63%68eckout",
		"https://supplier.example/%63%68%65%63%6b%6f%75%74",
		"https://supplier.example/chec%6B%6Fut",
		// The code of the capital letter is another number than the small one.
		"https://supplier.example/%43heckout",
		"https://supplier.example/chec%4bou%54",
		"https://supplier.example/%43%48%45%43%4B%4F%55%54",
	} {
		if !anyRuleMatches(denies, url) {
			t.Errorf("encoded deny bypass: %s", url)
		}
	}
	allows := rulesAtPriority(rules, 2)
	allow := regexp.MustCompile(allows[1].Condition.RegexFilter)
	for _, url := range []string{"https://supplier.example/?wc-ajax=add_to_cart", "https://supplier.example/?wc-ajax=add_to_cart#cart"} {
		if !allow.MatchString(url) {
			t.Errorf("exact query allow did not match %s", url)
		}
	}
	for _, url := range []string{"https://supplier.example/?x=1&wc-ajax=add_to_cart", "https://supplier.example/?wc-ajax=add_to_cart&x=1", "https://supplier.example/?wc-ajax=add_to_cart&wc-ajax=add_to_cart", "https://supplier.example/?wc-ajax=add_to_cart&wc-ajax=checkout", "https://supplier.example/?action=checkout&wc-ajax=add_to_cart", "https://supplier.example/?wc-ajax=", "https://supplier.example/orders?wc-ajax=add_to_cart", "https://supplier.example/orders/?wc-ajax=add_to_cart", "https://supplier.example//?wc-ajax=add_to_cart"} {
		if allow.MatchString(url) {
			t.Errorf("allow is wider than its page and query: %s", url)
		}
	}
}

// Chrome leaves main_frame out of a rule that names no request type. Without
// the full list, page navigations and page forms pass every rule here.
func TestEveryRuleNamesEveryRequestType(t *testing.T) {
	_, rules, err := compileTransactionPolicy(testTransactionPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(transactionPolicyResourceTypes, "main_frame") {
		t.Fatal("main_frame is missing from the request types")
	}
	for _, r := range rules {
		if !slices.Equal(r.Condition.ResourceTypes, transactionPolicyResourceTypes) {
			t.Errorf("rule %d (priority %d) covers only %v", r.ID, r.Priority, r.Condition.ResourceTypes)
		}
	}
}

func TestDenyQueryMatchesExactPairWithoutBroadeningPath(t *testing.T) {
	policy := testTransactionPolicy()
	policy.DenyRules = []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/", QueryParam: "action", QueryValue: "checkout"}}
	_, rules, err := compileTransactionPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	denies := rulesAtPriority(rules, 3)
	for _, url := range []string{
		"https://supplier.example/?action=checkout",
		"https://supplier.example/?x=1&action=checkout",
		"https://supplier.example/?action=checkout&x=1",
		"https://supplier.example/?action=cancel&action=checkout",
		// Deliberately widened: the parameter NAME is not alternated, so the
		// forbidden value is blocked under any name. A name is as encodable as
		// a value, so pinning it bought no safety, and Chrome's per-rule regex
		// budget cannot afford to alternate both.
		"https://supplier.example/?xaction=checkout",
		"https://supplier.example/?%61ction=checkout",
		"https://supplier.example/?action=%63heckout",
		"wss://supplier.example/?action=checkout",
	} {
		if !anyRuleMatches(denies, url) {
			t.Errorf("deny query bypass: %s", url)
		}
	}
	for _, url := range []string{
		"https://supplier.example/",
		"https://supplier.example/?action=cart",
		"https://supplier.example/?action=checkout-now",
		"https://supplier.example/?return=action%3Dcheckout",
	} {
		if anyRuleMatches(denies, url) {
			t.Errorf("deny query broadened to unrelated URL: %s", url)
		}
	}
}

func rulesAtPriority(rules []dnrRule, priority int) []dnrRule {
	var matches []dnrRule
	for _, rule := range rules {
		if rule.Priority == priority {
			matches = append(matches, rule)
		}
	}
	return matches
}

func anyRuleMatches(rules []dnrRule, url string) bool {
	for _, rule := range rules {
		if regexp.MustCompile("(?i)" + rule.Condition.RegexFilter).MatchString(url) {
			return true
		}
	}
	return false
}

func TestPrepareTransactionPolicyExtensionIsPrivateAndGeneratedOnly(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.RuntimeConfig{StateDir: stateDir, BrowserBinary: "/usr/bin/chromium", TransactionPolicy: testTransactionPolicy()}
	launch, err := PrepareTransactionPolicyExtension(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ExtensionPaths) != 0 || len(launch.ExtensionPaths) != 1 {
		t.Fatalf("operator=%v launch=%v", cfg.ExtensionPaths, launch.ExtensionPaths)
	}
	if got := filepath.Dir(launch.ExtensionPaths[0]); got != filepath.Join(stateDir, transactionPolicyStateRoot) {
		t.Fatalf("generation escaped policy root: %q", got)
	}
	if info, err := os.Stat(stateDir); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("StateDir permissions changed: %v %v", info, err)
	}
	for _, name := range []string{"manifest.json", "rules.json", "background.js"} {
		info, err := os.Stat(filepath.Join(launch.ExtensionPaths[0], name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("%s permissions = %o", name, info.Mode().Perm())
		}
	}
	info, err := os.Stat(filepath.Dir(launch.ExtensionPaths[0]))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("policy root mode = %v, %v", info.Mode(), err)
	}
	if err := validateTransactionPolicyLaunch(launch); err != nil {
		t.Fatalf("generated launch rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(launch.ExtensionPaths[0], "rules.json"), []byte("[]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateTransactionPolicyLaunch(launch); err == nil {
		t.Fatal("tampered generated policy passed launch validation")
	}
}

func TestPrepareTransactionPolicyExtensionRejectsExtensionsAndUnsafeState(t *testing.T) {
	cfg := &config.RuntimeConfig{StateDir: t.TempDir(), BrowserBinary: "/usr/bin/chromium", ExtensionPaths: []string{"/operator-extension"}, TransactionPolicy: testTransactionPolicy()}
	if _, err := PrepareTransactionPolicyExtension(cfg); err == nil {
		t.Fatal("operator extension accepted in policy mode")
	}
	state := t.TempDir()
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	cfg = &config.RuntimeConfig{StateDir: link, BrowserBinary: "/usr/bin/chromium", TransactionPolicy: testTransactionPolicy()}
	if _, err := PrepareTransactionPolicyExtension(cfg); err == nil {
		t.Fatal("symlink StateDir accepted")
	}
	state = t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(state, transactionPolicyStateRoot)); err != nil {
		t.Fatal(err)
	}
	cfg = &config.RuntimeConfig{StateDir: state, BrowserBinary: "/usr/bin/chromium", TransactionPolicy: testTransactionPolicy()}
	if _, err := PrepareTransactionPolicyExtension(cfg); err == nil {
		t.Fatal("symlink policy root accepted")
	}
}

func TestTransactionPolicyGenerationsAreDeterministicAndBounded(t *testing.T) {
	state := t.TempDir()
	cfg := &config.RuntimeConfig{StateDir: state, BrowserBinary: "/usr/bin/chromium", TransactionPolicy: testTransactionPolicy()}
	first, err := PrepareTransactionPolicyExtension(cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PrepareTransactionPolicyExtension(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if first.ExtensionPaths[0] != second.ExtensionPaths[0] {
		t.Fatalf("same content generation changed: %q != %q", first.ExtensionPaths[0], second.ExtensionPaths[0])
	}
	for i := 0; i < maxTransactionPolicyGenerations+2; i++ {
		cfg.TransactionPolicy.DenyRules = []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/checkout", PathSegment: strings.Repeat("x", i+1)}}
		if _, err := PrepareTransactionPolicyExtension(cfg); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(state, transactionPolicyStateRoot))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if transactionPolicyGenerationName.MatchString(entry.Name()) {
			count++
		}
	}
	if count > maxTransactionPolicyGenerations {
		t.Fatalf("generations not retained: %d", count)
	}
}

func TestExactTransactionPolicyRulesetState(t *testing.T) {
	if !hasExactTransactionPolicyRulesets([]string{transactionPolicyRulesetID}) {
		t.Fatal("exact generated ruleset was rejected")
	}
	for _, ids := range [][]string{nil, {"other"}, {transactionPolicyRulesetID, "other"}, {"prefix-" + transactionPolicyRulesetID}} {
		if hasExactTransactionPolicyRulesets(ids) {
			t.Fatalf("non-exact ruleset state accepted: %v", ids)
		}
	}
}

func TestValidateTransactionPolicyLaunchRejectsSpoofedPathAndFallback(t *testing.T) {
	cfg := &config.RuntimeConfig{StateDir: t.TempDir(), TransactionPolicy: testTransactionPolicy()}
	if err := validateTransactionPolicyLaunch(cfg); err == nil {
		t.Fatal("missing binary accepted")
	}
	cfg.BrowserBinary = "/Applications/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing"
	cfg.ExtensionPaths = []string{filepath.Join(cfg.StateDir, "transaction-policy-extension-spoof")}
	if err := validateTransactionPolicyLaunch(cfg); err == nil || strings.Contains(err.Error(), "Google Chrome Stable") {
		t.Fatalf("Chrome for Testing was classified as Stable: %v", err)
	}
	cfg.BrowserBinary = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	if err := validateTransactionPolicyLaunch(cfg); err == nil || !strings.Contains(err.Error(), "Google Chrome Stable") {
		t.Fatalf("Google Chrome Stable was accepted or misclassified: %v", err)
	}
	cfg.BrowserBinary = "/usr/bin/chromium"
	cfg.ExtensionPaths = []string{filepath.Join(cfg.StateDir, "transaction-policy-extension-spoof")}
	if err := validateTransactionPolicyLaunch(cfg); err == nil {
		t.Fatal("spoofed generated path accepted")
	}
	if _, _, _, err := startBrowserWithRemoteAllocator(t.Context(), cfg, nil, 9222, "", launchGeoAlignment{}); err == nil {
		t.Fatal("direct fallback bypassed validation")
	}
}

// TestDenyRuleCountDoesNotScaleWithPathLength pins the property whose loss took
// the browser down: deny rules were expanded into one regex per encodable
// character, so rule count scaled with the length of every configured path. A
// real 16-host policy compiled to 25840 rules against Chrome's 25000 limit,
// failed closed, and left every instance unable to initialise its browser.
func TestDenyRuleCountDoesNotScaleWithPathLength(t *testing.T) {
	short := config.TransactionPolicyConfig{Enabled: true, Hosts: []string{"supplier.example"}, DenyRules: []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/pay"}}}
	long := config.TransactionPolicyConfig{Enabled: true, Hosts: []string{"supplier.example"}, DenyRules: []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/a-very-long-checkout-and-payment-confirmation-path"}}}

	_, shortRules, err := compileTransactionPolicy(short)
	if err != nil {
		t.Fatal(err)
	}
	_, longRules, err := compileTransactionPolicy(long)
	if err != nil {
		t.Fatal(err)
	}
	if len(shortRules) != len(longRules) {
		t.Fatalf("rule count scales with path length: %d vs %d", len(shortRules), len(longRules))
	}

	// A policy the size of the deployed one must stay well inside the limit.
	hosts := make([]string, 0, 16)
	for i := 0; i < 16; i++ {
		hosts = append(hosts, fmt.Sprintf("supplier%d.example", i))
	}
	deny := make([]config.TransactionPolicyRule, 0, 120)
	for i := 0; i < 120; i++ {
		deny = append(deny, config.TransactionPolicyRule{Method: "*", PathPrefix: "/", PathSegment: fmt.Sprintf("checkout-step-%d", i)})
	}
	allow := make([]config.TransactionPolicyRule, 0, 17)
	for i := 0; i < 17; i++ {
		allow = append(allow, config.TransactionPolicyRule{Method: "POST", PathPrefix: fmt.Sprintf("/cart/%d", i)})
	}
	_, rules, err := compileTransactionPolicy(config.TransactionPolicyConfig{Enabled: true, Hosts: hosts, DenyRules: deny, AllowRules: allow})
	if err != nil {
		t.Fatalf("deployed-size policy failed to compile: %v", err)
	}
	// Blocks are emitted once and scoped by requestDomains; only allows are
	// still per host. 120 denies + (17 allows x 16 hosts) + 1 catch-all block.
	if want := 120 + 17*16 + 1; len(rules) != want {
		t.Fatalf("deployed-size policy = %d rules, want %d", len(rules), want)
	}
	// Chrome's regex cap, not the general rule cap, is the binding limit.
	regexRules := 0
	for _, r := range rules {
		if r.Condition.RegexFilter != "" {
			regexRules++
		}
	}
	if regexRules > maxTransactionPolicyRegexRules/2 {
		t.Fatalf("deployed-size policy uses %d of %d regex rules, leaving too little headroom", regexRules, maxTransactionPolicyRegexRules)
	}
}

// TestAllowRulesAreScopedByExactHostNotRequestDomains pins the asymmetry that
// makes cross-host rule collapsing safe. Blocks may be widened, because a wider
// block only ever blocks more. Allows may not: requestDomains matches listed
// domains and their subdomains, so collapsing allows onto it would grant a
// payment permission on hosts the operator never listed.
func TestAllowRulesAreScopedByExactHostNotRequestDomains(t *testing.T) {
	policy := testTransactionPolicy()
	policy.Hosts = []string{"supplier.example", "other.example"}
	_, rules, err := compileTransactionPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rulesAtPriority(rules, 2) {
		if len(r.Condition.RequestDomains) != 0 {
			t.Fatalf("allow rule scoped by requestDomains: %#v", r.Condition)
		}
		if !strings.Contains(r.Condition.RegexFilter, "supplier\\.example") &&
			!strings.Contains(r.Condition.RegexFilter, "other\\.example") {
			t.Fatalf("allow rule is not anchored to an exact host: %s", r.Condition.RegexFilter)
		}
	}
	for _, group := range [][]dnrRule{rulesAtPriority(rules, 3), rulesAtPriority(rules, 1)} {
		for _, r := range group {
			if len(r.Condition.RequestDomains) != 2 {
				t.Fatalf("block rule not scoped to both hosts: %#v", r.Condition)
			}
		}
	}
	// An allow must not leak onto a host that merely shares a suffix.
	allows := rulesAtPriority(rules, 2)
	for _, r := range allows {
		re := regexp.MustCompile(r.Condition.RegexFilter)
		if re.MatchString("https://evil-supplier.example/cart") {
			t.Fatalf("allow matched an unlisted host: %s", r.Condition.RegexFilter)
		}
	}
}

// countAlternations counts "(x|%XX)" groups, the unit Chrome's per-rule regex
// program budget is spent on.
func countAlternations(regex string) int {
	// "(/|%2F)" separators also contain "|%" but are fixed structural cost that
	// the measured budget already accounts for; only per-character groups count.
	return strings.Count(regex, "|%") - strings.Count(regex, "(/|%2F)")
}

// A deny whose token exceeds the budget must still match the token and every
// percent-encoded spelling of it. Truncating without the wildcard tail would
// fail OPEN: the rule would quietly stop blocking the thing it names.
func TestOverBudgetDenyStaysEncodingCompleteAndFailsClosed(t *testing.T) {
	policy := testTransactionPolicy()
	policy.DenyRules = []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/", PathSegment: "confirm_order"}}
	_, rules, err := compileTransactionPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	denies := rulesAtPriority(rules, 3)
	for _, url := range []string{
		"https://supplier.example/confirm_order",
		"https://supplier.example/%63onfirm_order",
		"https://supplier.example/confirm_%6Frder",
		"https://supplier.example/%63%6F%6E%66%69%72%6D%5F%6F%72%64%65%72",
		"https://supplier.example/shop/confirm_order",
		"https://supplier.example/confirm_order?x=1",
	} {
		if !anyRuleMatches(denies, url) {
			t.Errorf("over-budget deny failed open: %s", url)
		}
	}
	// The widening is bounded: it cannot cross a path boundary.
	for _, url := range []string{
		"https://supplier.example/confirm",
		"https://supplier.example/cart",
	} {
		if anyRuleMatches(denies, url) {
			t.Errorf("widened deny escaped its path segment: %s", url)
		}
	}
}

// Every generated rule must stay inside the measured Chrome budget. Over it,
// Chrome does not reject the rule, it activates a ruleset with the rule
// missing, so this is the only thing standing between us and a silent no-op.
func TestNoRuleExceedsChromeRegexBudget(t *testing.T) {
	policy := testTransactionPolicy()
	policy.DenyRules = []config.TransactionPolicyRule{
		{Method: "*", PathPrefix: "/", PathSegment: "confirm_order"},
		{Method: "*", PathPrefix: "/", QueryParam: "wc-ajax", QueryValue: "confirm_order"},
		{Method: "*", PathPrefix: "/a_very_long_prefix_indeed", PathSegment: "place_order"},
	}
	_, rules, err := compileTransactionPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if n := countAlternations(r.Condition.RegexFilter); n > maxAlternatedCharsPerRule {
			t.Errorf("rule %d has %d alternations, budget is %d: %s", r.ID, n, maxAlternatedCharsPerRule, r.Condition.RegexFilter)
		}
	}
}

// Allows must never be widened or truncated. A widened allow grants payment
// permission on a URL nobody approved.
func TestAllowsAreNeverWidenedByTheBudget(t *testing.T) {
	policy := testTransactionPolicy()
	policy.AllowRules = []config.TransactionPolicyRule{{Method: "*", PathPrefix: "/customer/account/login/extra/long/path"}}
	_, rules, err := compileTransactionPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	allows := rulesAtPriority(rules, 2)
	if len(allows) != 1 {
		t.Fatalf("allow rules = %d, want 1", len(allows))
	}
	for _, r := range allows {
		if strings.Contains(r.Condition.RegexFilter, "[^/?#]*(") || countAlternations(r.Condition.RegexFilter) > 0 {
			t.Errorf("allow was widened or alternated: %s", r.Condition.RegexFilter)
		}
		if !strings.Contains(r.Condition.RegexFilter, regexp.QuoteMeta("/customer/account/login/extra/long/path")) {
			t.Errorf("allow lost its exact path: %s", r.Condition.RegexFilter)
		}
	}
}
