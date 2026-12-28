// SPDX-License-Identifier: Apache-2.0

package cluster_test

import (
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	"kubusan.io/kubusan/api/v1alpha1"
	"kubusan.io/kubusan/internal/common/config"
	"kubusan.io/kubusan/internal/manager/cluster"
)

// KSA-28 executable rule contract: the production recording rules
// (deploy/kubernetes/metrics/recording-rules.yaml) and the fixture
// rule set (testdata/metrics-rule-contract.yaml) are PARSED FROM
// THEIR REAL FILES and evaluated against synthetic series sets, so
// the four acceptance cases of the issue are machine-checked:
// duplicate targets, idle I/O (0 rate), multipath column duplicates
// and stale reporters (series gone after FreshWindow).
//
// Why not promtool: it is wired neither into the Makefile nor CI, is
// not installed in the build image, and the promql engine is not
// vendored (and stays that way - vendoring prometheus/prometheus for
// one test is out of scope).  So the expression arithmetic the two
// rule files actually use is re-implemented here in miniature:
// rate over a [window] of exactly two synthetic samples, sum/max/
// count by, clamp_min, absent, scalar and 1:1 vector arithmetic
// (inner join, NaN results dropped, scalar/vector division keeps
// Inf like Prometheus does), and `* on (...) group_left (...)`
// many-to-one joins including the duplicate-series-on-the-one-side
// error.  Anything outside that subset fails the parser loudly, so
// the model cannot silently drift away from the files it checks.

// ---------------------------------------------------------------------------
// synthetic series model
// ---------------------------------------------------------------------------

// vecSample is one instant-vector sample; labels never carry __name__
// (metric names select, they do not match, in every expression here).
type vecSample struct {
	labels map[string]string
	value  float64
}

// promValue is either a scalar or an instant vector.
type promValue struct {
	isScalar bool
	scalar   float64
	vector   []vecSample
}

// counterSeries feeds rate(): exactly two samples one rule interval
// apart (before = ts-window, after = ts), so rate = delta / window -
// Prometheus' extrapolation factors are 1 for that layout.
type counterSeries struct {
	labels        map[string]string
	before, after float64
}

// ruleEnv resolves rate(metric[...]) from counters and bare metric
// selectors from instants.
type ruleEnv struct {
	counters map[string][]counterSeries
	instants map[string][]vecSample
}

// ---------------------------------------------------------------------------
// lexer + recursive-descent evaluator for the modelled PromQL subset
// ---------------------------------------------------------------------------

type promptKind int

const (
	tIdent promptKind = iota
	tNum
	tPunct
	tDur
	tEOF
)

type prompt struct {
	kind promptKind
	text string
	num  float64
}

func lexRule(s string) ([]prompt, error) {
	var toks []prompt
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '[':
			j := strings.IndexByte(s[i:], ']')
			if j < 0 {
				return nil, fmt.Errorf("unterminated [ in %q", s)
			}
			toks = append(toks, prompt{kind: tDur, text: s[i+1 : i+j]})
			i += j + 1
		case isNameStart(c):
			j := i
			for j < len(s) && isNameByte(s[j]) {
				j++
			}
			toks = append(toks, prompt{kind: tIdent, text: s[i:j]})
			i = j
		case (c >= '0' && c <= '9') || c == '.':
			tok, n, err := lexNumber(s[i:])
			if err != nil {
				return nil, err
			}
			toks = append(toks, tok)
			i += n
		default:
			op, ok := matchPunct(s[i:])
			if !ok {
				return nil, fmt.Errorf("unexpected %q at %d in %q", c, i, s)
			}
			toks = append(toks, prompt{kind: tPunct, text: op})
			i += len(op)
		}
	}
	return append(toks, prompt{kind: tEOF}), nil
}

// matchPunct recognises the operator/punctuation table at the head of
// s, longest token first.
func matchPunct(s string) (string, bool) {
	for _, two := range []string{">=", "<=", "==", "!="} {
		if strings.HasPrefix(s, two) {
			return two, true
		}
	}
	switch s[0] {
	case '(', ')', ',', '>', '<', '+', '-', '*', '/':
		return s[:1], true
	}
	return "", false
}

// lexNumber scans a float literal (1000, 1e-9, 1000000) at the head
// of s and returns its token plus the consumed length.
func lexNumber(s string) (prompt, int, error) {
	j := 0
	for j < len(s) {
		e := s[j]
		if (e >= '0' && e <= '9') || e == '.' || e == 'e' || e == 'E' ||
			((e == '+' || e == '-') && j > 0 && (s[j-1] == 'e' || s[j-1] == 'E')) {
			j++
			continue
		}
		break
	}
	f, err := strconv.ParseFloat(s[:j], 64)
	if err != nil {
		return prompt{}, 0, fmt.Errorf("bad number %q: %w", s[:j], err)
	}
	return prompt{kind: tNum, text: s[:j], num: f}, j, nil
}

func isNameStart(c byte) bool {
	return c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isNameByte(c byte) bool { return isNameStart(c) || (c >= '0' && c <= '9') }

type ruleParser struct {
	toks []prompt
	pos  int
	env  ruleEnv
}

func (p *ruleParser) peek() prompt { return p.toks[p.pos] }
func (p *ruleParser) next() prompt { t := p.toks[p.pos]; p.pos++; return t }

func (p *ruleParser) wantPunct(text string) error {
	t := p.next()
	if t.kind != tPunct || t.text != text {
		return fmt.Errorf("expected %q, got %q", text, t.text)
	}
	return nil
}

func evalRule(expr string, e ruleEnv) (promValue, error) {
	toks, err := lexRule(expr)
	if err != nil {
		return promValue{}, err
	}
	p := &ruleParser{toks: toks, env: e}
	v, err := p.parseExpr()
	if err != nil {
		return promValue{}, fmt.Errorf("%q: %w", expr, err)
	}
	if p.peek().kind != tEOF {
		return promValue{}, fmt.Errorf("%q: trailing %q", expr, p.peek().text)
	}
	return v, nil
}

func (p *ruleParser) parseExpr() (promValue, error) {
	left, err := p.parseAdd()
	if err != nil {
		return promValue{}, err
	}
	if t := p.peek(); t.kind == tPunct && isCompare(t.text) {
		p.next()
		right, err := p.parseAdd()
		if err != nil {
			return promValue{}, err
		}
		return filterCompare(left, t.text, right)
	}
	return left, nil
}

func isCompare(op string) bool {
	return op == ">" || op == ">=" || op == "<" || op == "<=" || op == "==" || op == "!="
}

func (p *ruleParser) parseAdd() (promValue, error) {
	left, err := p.parseMul()
	if err != nil {
		return promValue{}, err
	}
	for {
		t := p.peek()
		if t.kind != tPunct || (t.text != "+" && t.text != "-") {
			return left, nil
		}
		p.next()
		right, err := p.parseMul()
		if err != nil {
			return promValue{}, err
		}
		left = arith(left, right, t.text)
	}
}

func (p *ruleParser) parseMul() (promValue, error) {
	left, err := p.parseOperand()
	if err != nil {
		return promValue{}, err
	}
	for {
		t := p.peek()
		if t.kind != tPunct || (t.text != "*" && t.text != "/") {
			return left, nil
		}
		p.next()
		if t.text == "*" && p.peek().kind == tIdent && p.peek().text == "on" {
			if left, err = p.parseJoin(left); err != nil {
				return promValue{}, err
			}
			continue
		}
		right, err := p.parseOperand()
		if err != nil {
			return promValue{}, err
		}
		left = arith(left, right, t.text)
	}
}

// parseJoin parses `on (labels) group_left (labels) operand` (the
// token stream sits right after the '*') against an already-parsed
// left operand.
func (p *ruleParser) parseJoin(left promValue) (promValue, error) {
	p.next() // "on"
	onLabels, err := p.parseLabelList()
	if err != nil {
		return promValue{}, err
	}
	if t := p.peek(); t.kind != tIdent || t.text != "group_left" {
		return promValue{}, errors.New("only `on (...) group_left (...)` joins are modelled")
	}
	p.next()
	glLabels := []string{}
	if p.peek().kind == tPunct && p.peek().text == "(" {
		if glLabels, err = p.parseLabelList(); err != nil {
			return promValue{}, err
		}
	}
	right, err := p.parseOperand()
	if err != nil {
		return promValue{}, err
	}
	return joinManyToOne(left, right, onLabels, glLabels)
}

func (p *ruleParser) parseLabelList() ([]string, error) {
	if err := p.wantPunct("("); err != nil {
		return nil, err
	}
	var labels []string
	for {
		t := p.next()
		if t.kind != tIdent {
			return nil, fmt.Errorf("expected label name, got %q", t.text)
		}
		labels = append(labels, t.text)
		sep := p.next()
		if sep.kind == tPunct && sep.text == ")" {
			return labels, nil
		}
		if sep.kind != tPunct || sep.text != "," {
			return nil, fmt.Errorf("expected ',' or ')' in label list, got %q", sep.text)
		}
	}
}

func (p *ruleParser) parseOperand() (promValue, error) {
	if t := p.peek(); t.kind == tPunct && t.text == "-" {
		p.next()
		v, err := p.parsePrimary()
		if err != nil {
			return promValue{}, err
		}
		if v.isScalar {
			return promValue{isScalar: true, scalar: -v.scalar}, nil
		}
		for i := range v.vector {
			v.vector[i].value = -v.vector[i].value
		}
		return v, nil
	}
	return p.parsePrimary()
}

func (p *ruleParser) parsePrimary() (promValue, error) {
	tok := p.next()
	switch tok.kind {
	case tNum:
		return promValue{isScalar: true, scalar: tok.num}, nil
	case tPunct:
		if tok.text == "(" {
			v, err := p.parseExpr()
			if err != nil {
				return promValue{}, err
			}
			return v, p.wantPunct(")")
		}
		return promValue{}, fmt.Errorf("unexpected %q", tok.text)
	case tIdent:
		return p.parseIdentExpr(tok.text)
	default:
		return promValue{}, fmt.Errorf("unexpected token %q", tok.text)
	}
}

func (p *ruleParser) parseIdentExpr(name string) (promValue, error) {
	switch name {
	case "sum", "max", "count":
		if t := p.peek(); t.kind != tIdent || t.text != "by" {
			return promValue{}, fmt.Errorf("aggregate %s without by is not modelled", name)
		}
		p.next()
		labels, err := p.parseLabelList()
		if err != nil {
			return promValue{}, err
		}
		inner, err := p.parseParenExpr()
		if err != nil {
			return promValue{}, err
		}
		return aggregate(name, labels, inner)
	case "rate":
		if err := p.wantPunct("("); err != nil {
			return promValue{}, err
		}
		metric := p.next()
		if metric.kind != tIdent {
			return promValue{}, fmt.Errorf("rate() needs a bare metric, got %q", metric.text)
		}
		win := p.next()
		if win.kind != tDur {
			return promValue{}, fmt.Errorf("rate() needs a [window], got %q", win.text)
		}
		secs, err := windowSeconds(win.text)
		if err != nil {
			return promValue{}, err
		}
		if err := p.wantPunct(")"); err != nil {
			return promValue{}, err
		}
		var out []vecSample
		for _, c := range p.env.counters[metric.text] {
			if c.after < c.before {
				return promValue{}, fmt.Errorf("rate(): counter reset on %s not modelled", metric.text)
			}
			out = append(out, vecSample{labels: c.labels, value: (c.after - c.before) / secs})
		}
		return promValue{vector: out}, nil
	case "clamp_min":
		if err := p.wantPunct("("); err != nil {
			return promValue{}, err
		}
		inner, err := p.parseExpr()
		if err != nil {
			return promValue{}, err
		}
		if err := p.wantPunct(","); err != nil {
			return promValue{}, err
		}
		bound := p.next()
		if bound.kind != tNum {
			return promValue{}, fmt.Errorf("clamp_min bound must be a scalar, got %q", bound.text)
		}
		if err := p.wantPunct(")"); err != nil {
			return promValue{}, err
		}
		if inner.isScalar {
			return promValue{isScalar: true, scalar: math.Max(inner.scalar, bound.num)}, nil
		}
		for i := range inner.vector {
			inner.vector[i].value = math.Max(inner.vector[i].value, bound.num)
		}
		return inner, nil
	case "absent":
		if err := p.wantPunct("("); err != nil {
			return promValue{}, err
		}
		metric := p.next()
		if metric.kind != tIdent {
			return promValue{}, fmt.Errorf("absent() needs a bare metric, got %q", metric.text)
		}
		if err := p.wantPunct(")"); err != nil {
			return promValue{}, err
		}
		if len(p.env.instants[metric.text]) == 0 {
			return promValue{vector: []vecSample{{labels: map[string]string{}, value: 1}}}, nil
		}
		return promValue{vector: nil}, nil
	default:
		// bare selector: the name selects, it is not a label.
		return promValue{vector: p.env.instants[name]}, nil
	}
}

func (p *ruleParser) parseParenExpr() (promValue, error) {
	if err := p.wantPunct("("); err != nil {
		return promValue{}, err
	}
	v, err := p.parseExpr()
	if err != nil {
		return promValue{}, err
	}
	return v, p.wantPunct(")")
}

func windowSeconds(d string) (float64, error) {
	if d == "" {
		return 0, errors.New("empty window")
	}
	unit := d[len(d)-1]
	var mult float64
	switch unit {
	case 's':
		mult = 1
	case 'm':
		mult = 60
	case 'h':
		mult = 3600
	case 'd':
		mult = 86400
	default:
		return 0, fmt.Errorf("unsupported window unit %q", unit)
	}
	n, err := strconv.ParseFloat(d[:len(d)-1], 64)
	if err != nil {
		return 0, fmt.Errorf("bad window %q: %w", d, err)
	}
	return n * mult, nil
}

// ---------------------------------------------------------------------------
// vector semantics
// ---------------------------------------------------------------------------

func labelKey(labels map[string]string) string {
	names := make([]string, 0, len(labels))
	for n := range labels {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s=%s\x00", n, labels[n])
	}
	return b.String()
}

func aggregate(kind string, by []string, inner promValue) (promValue, error) {
	if inner.isScalar {
		return promValue{}, fmt.Errorf("%s by needs a vector", kind)
	}
	type acc struct {
		labels map[string]string
		n      float64
		sum    float64
		max    float64
	}
	var order []*acc
	byKey := map[string]*acc{}
	for _, s := range inner.vector {
		group := make(map[string]string, len(by))
		vals := make([]string, 0, len(by))
		for _, l := range by {
			v := s.labels[l]
			group[l] = v
			vals = append(vals, v)
		}
		key := strings.Join(vals, "\x00")
		a := byKey[key]
		if a == nil {
			a = &acc{labels: group, max: -math.Inf(1)}
			byKey[key] = a
			order = append(order, a)
		}
		a.n++
		a.sum += s.value
		a.max = math.Max(a.max, s.value)
	}
	out := make([]vecSample, 0, len(order))
	for _, a := range order {
		v := 0.0
		switch kind {
		case "sum":
			v = a.sum
		case "max":
			v = a.max
		case "count":
			v = a.n
		}
		// Prometheus drops empty-valued labels from results.
		res := map[string]string{}
		for l, val := range a.labels {
			if val != "" {
				res[l] = val
			}
		}
		out = append(out, vecSample{labels: res, value: v})
	}
	return promValue{vector: out}, nil
}

func filterCompare(left promValue, op string, right promValue) (promValue, error) {
	if left.isScalar || !right.isScalar {
		return promValue{}, errors.New("comparisons are only modelled vector op scalar")
	}
	var out []vecSample
	for _, s := range left.vector {
		keep := false
		switch op {
		case ">":
			keep = s.value > right.scalar
		case ">=":
			keep = s.value >= right.scalar
		case "<":
			keep = s.value < right.scalar
		case "<=":
			keep = s.value <= right.scalar
		case "==":
			keep = s.value == right.scalar
		case "!=":
			keep = s.value != right.scalar
		}
		if keep {
			out = append(out, s)
		}
	}
	return promValue{vector: out}, nil
}

func arith(a, b promValue, op string) promValue {
	apply := func(x, y float64) float64 {
		switch op {
		case "+":
			return x + y
		case "-":
			return x - y
		case "*":
			return x * y
		default:
			return x / y
		}
	}
	switch {
	case a.isScalar && b.isScalar:
		return promValue{isScalar: true, scalar: apply(a.scalar, b.scalar)}
	case a.isScalar:
		out := make([]vecSample, 0, len(b.vector))
		for _, s := range b.vector {
			v := apply(a.scalar, s.value)
			if !math.IsNaN(v) {
				out = append(out, vecSample{labels: s.labels, value: v})
			}
		}
		return promValue{vector: out}
	case b.isScalar:
		out := make([]vecSample, 0, len(a.vector))
		for _, s := range a.vector {
			v := apply(s.value, b.scalar)
			if !math.IsNaN(v) {
				out = append(out, vecSample{labels: s.labels, value: v})
			}
		}
		return promValue{vector: out}
	default:
		right := map[string]vecSample{}
		for _, s := range b.vector {
			right[labelKey(s.labels)] = s
		}
		var out []vecSample
		for _, s := range a.vector {
			o, ok := right[labelKey(s.labels)]
			if !ok {
				continue // 1:1 is an inner join on identical label sets
			}
			v := apply(s.value, o.value)
			if !math.IsNaN(v) {
				out = append(out, vecSample{labels: s.labels, value: v})
			}
		}
		return promValue{vector: out}
	}
}

// joinManyToOne models `left * on (labels) group_left (labels) right`:
// many left series per on-key, at most one right series - more is the
// duplicate-series error that broke the live inventory join (PR #295).
func joinManyToOne(left, right promValue, on, groupLeft []string) (promValue, error) {
	if left.isScalar || right.isScalar {
		return promValue{}, errors.New("joins need two vectors")
	}
	byKey := map[string][]vecSample{}
	for _, s := range right.vector {
		vals := make([]string, 0, len(on))
		for _, l := range on {
			vals = append(vals, s.labels[l])
		}
		key := strings.Join(vals, "\x00")
		byKey[key] = append(byKey[key], s)
	}
	var out []vecSample
	for _, l := range left.vector {
		vals := make([]string, 0, len(on))
		for _, name := range on {
			vals = append(vals, l.labels[name])
		}
		group := byKey[strings.Join(vals, "\x00")]
		if len(group) == 0 {
			continue
		}
		if len(group) > 1 {
			return promValue{}, fmt.Errorf(
				"found duplicate series for the match group %v on the 1-side of the binary operation",
				vals)
		}
		merged := make(map[string]string, len(l.labels)+len(groupLeft))
		for k, v := range l.labels {
			merged[k] = v
		}
		for _, name := range groupLeft {
			if v := group[0].labels[name]; v != "" {
				merged[name] = v
			}
		}
		out = append(out, vecSample{labels: merged, value: l.value * group[0].value})
	}
	return promValue{vector: out}, nil
}

// ---------------------------------------------------------------------------
// rule files
// ---------------------------------------------------------------------------

type ruleSpec struct {
	Record string `json:"record,omitempty"`
	Alert  string `json:"alert,omitempty"`
	Expr   string `json:"expr"`
}

type ruleGroup struct {
	Name  string     `json:"name"`
	Rules []ruleSpec `json:"rules"`
}

type ruleDoc struct {
	// deploy/kubernetes ships the PrometheusRule CR flavour, the
	// fixture the native promtool format; accept both.
	Spec struct {
		Groups []ruleGroup `json:"groups"`
	} `json:"spec"`
	Groups []ruleGroup `json:"groups"`
}

func loadRuleExprs(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G304 -- callers pass hardcoded test-constant paths
	if err != nil {
		t.Fatal(err)
	}
	var doc ruleDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	groups := doc.Spec.Groups
	if len(groups) == 0 {
		groups = doc.Groups
	}
	exprs := map[string]string{}
	for _, g := range groups {
		for _, r := range g.Rules {
			name := r.Record
			if name == "" {
				name = r.Alert
			}
			if name == "" || r.Expr == "" {
				t.Fatalf("%s: rule without name or expr", path)
			}
			exprs[name] = r.Expr
		}
	}
	if len(exprs) == 0 {
		t.Fatalf("%s: no rules found", path)
	}
	return exprs
}

const (
	contractRulesPath = "testdata/metrics-rule-contract.yaml"
	prodRulesPath     = "../../../deploy/kubernetes/metrics/recording-rules.yaml"
)

func evalVector(t *testing.T, expr string, e ruleEnv) []vecSample {
	t.Helper()
	v, err := evalRule(expr, e)
	if err != nil {
		t.Fatalf("eval %q: %v", expr, err)
	}
	if v.isScalar {
		t.Fatalf("eval %q: scalar result, want vector", expr)
	}
	return v.vector
}

func sampleOf(labels map[string]string, value float64) vecSample {
	return vecSample{labels: labels, value: value}
}

func wantEmpty(t *testing.T, what string, got []vecSample) {
	t.Helper()
	if len(got) != 0 {
		t.Errorf("%s: want no firing series, got %v", what, got)
	}
}

// ---------------------------------------------------------------------------
// the four KSA-28 cases
// ---------------------------------------------------------------------------

// collectorInstants gathers the real inventory gauges for one scrape
// target: leader=true exports, standby exports nothing.
func collectorInstants(t *testing.T, inv *v1alpha1.KubuSanDeviceInventory, leader bool) map[string][]vecSample {
	t.Helper()
	cl := crfake.NewClientBuilder().WithScheme(config.Scheme).WithObjects(inv).Build()
	reg := prometheus.NewRegistry()
	export := func() bool { return leader }
	if err := reg.Register(&cluster.InventoryMetrics{Client: cl, Leader: export}); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]vecSample{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out[f.GetName()] = append(out[f.GetName()], vecSample{labels: labels, value: m.GetGauge().GetValue()})
		}
	}
	return out
}

func contractInventory(nodeAges map[string]time.Duration) *v1alpha1.KubuSanDeviceInventory {
	inv := &v1alpha1.KubuSanDeviceInventory{}
	inv.Name = config.DeviceInventoryCRName
	inv.Namespace = config.Namespace
	inv.Status.Devices = []v1alpha1.DeviceInventoryEntry{{
		WWID:        "6001405aaa",
		SizeBytes:   100 << 30,
		VgName:      "kubusan-vg",
		SeenOnNodes: []string{"n1", "n2"},
		PvOnNodes:   []string{"n1", "n2"},
	}}
	names := make([]string, 0, len(nodeAges))
	for n := range nodeAges {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		inv.Status.Nodes = append(inv.Status.Nodes, v1alpha1.DeviceInventoryNode{
			Name:       n,
			ObservedAt: metav1.NewTime(time.Now().Add(nodeAges[n])),
			Devices: []v1alpha1.InventoryDevice{
				{WWID: "6001405aaa", SizeBytes: 100 << 30, VgName: "kubusan-vg"},
			},
		})
	}
	return inv
}

func mergeInstants(sets ...map[string][]vecSample) map[string][]vecSample {
	out := map[string][]vecSample{}
	for _, s := range sets {
		for name, v := range s {
			out[name] = append(out[name], v...)
		}
	}
	return out
}

func busyRows(rows ...vecSample) map[string][]vecSample {
	return map[string][]vecSample{"kubusan:disk_percent_busy": rows}
}

// Case 1 (duplicate targets): leader-only export makes the fleet-view
// join work; a second exporting replica is exactly the live-cluster
// failure - the count alert fires and the group_left join errors.
func TestRuleContractDuplicateTargets(t *testing.T) {
	exprs := loadRuleExprs(t, contractRulesPath)
	inv := contractInventory(map[string]time.Duration{"n1": 0, "n2": time.Minute})

	healthy := mergeInstants(
		collectorInstants(t, inv, true),  // leader target
		collectorInstants(t, inv, false), // standby target: exports nothing
	)
	// The regressed build: both replicas export the fleet view.
	dup := mergeInstants(
		collectorInstants(t, inv, true),
		collectorInstants(t, inv, true),
	)

	count := exprs["KubuSanInventoryDuplicateSeries"]
	wantEmpty(t, "count alert, leader-only export", evalVector(t, count, ruleEnv{instants: healthy}))
	fired := evalVector(t, count, ruleEnv{instants: dup})
	if len(fired) != 1 || fired[0].value != 2 || fired[0].labels["wwid"] != "6001405aaa" {
		t.Errorf("count alert, duplicate targets: want one series wwid=6001405aaa value 2, got %+v", fired)
	}

	join := exprs["kubusan:disk_busy_on_inventory"]
	left := busyRows(sampleOf(map[string]string{"node": "n1", "device": "dm-0", "wwid": "6001405aaa"}, 30))
	got := evalVector(t, join, ruleEnv{instants: mergeInstants(left, healthy)})
	if len(got) != 1 || got[0].value != 30 || got[0].labels["vg"] != "kubusan-vg" {
		t.Fatalf("join, healthy: want one row value 30 vg=kubusan-vg, got %+v", got)
	}
	if _, err := evalRule(join, ruleEnv{instants: mergeInstants(left, dup)}); err == nil ||
		!strings.Contains(err.Error(), "duplicate series") {
		t.Errorf("join, duplicate targets: want duplicate-series error, got %v", err)
	}
}

// Case 2 (idle I/O, 0 rate): the production await expression must
// report exactly 0 for a silent device (clamp_min guard), and the
// alert on top must stay quiet - while a genuinely slow device still
// pages.  The load table doubles as the KSA-28 unit pin: seconds
// counters in, milliseconds out (no 1000x inflation).
func TestRuleContractIdleIO(t *testing.T) {
	prod := loadRuleExprs(t, prodRulesPath)
	fixture := loadRuleExprs(t, contractRulesPath)

	dev := map[string]string{"node": "n1", "device": "dm-0", "wwid": "6001405aaa"}
	idleCounters := map[string][]counterSeries{}
	for _, m := range []string{
		"kubusan_disk_read_bytes_total", "kubusan_disk_written_bytes_total",
		"kubusan_disk_reads_completed_total", "kubusan_disk_writes_completed_total",
		"kubusan_disk_read_seconds_total", "kubusan_disk_write_seconds_total",
		"kubusan_disk_io_seconds_total",
	} {
		idleCounters[m] = []counterSeries{{labels: dev, before: 12345, after: 12345}}
	}
	idle := ruleEnv{counters: idleCounters}

	for _, name := range []string{
		"kubusan:disk_await_milliseconds", "kubusan:disk_percent_busy",
		"kubusan:disk_read_kbytes_per_second",
	} {
		got := evalVector(t, prod[name], idle)
		if len(got) != 1 {
			t.Fatalf("%s idle: want 1 series, got %+v", name, got)
		}
		if math.IsNaN(got[0].value) || math.IsInf(got[0].value, 0) {
			t.Fatalf("%s idle: want 0, got %v (NaN/Inf leak)", name, got[0].value)
		}
		if got[0].value != 0 {
			t.Errorf("%s idle: want exactly 0, got %v", name, got[0].value)
		}
	}

	alert := fixture["KubuSanDiskIdleAwaitSpikes"]
	quiet := map[string][]vecSample{
		"kubusan:disk_await_milliseconds": {sampleOf(dev, 0)},
	}
	wantEmpty(t, "await alert on idle", evalVector(t, alert, ruleEnv{instants: quiet}))
	fired := evalVector(t, alert, ruleEnv{instants: map[string][]vecSample{
		"kubusan:disk_await_milliseconds": {sampleOf(dev, 1500)},
	}})
	if len(fired) != 1 {
		t.Errorf("await alert on slow device: want 1 firing series, got %+v", fired)
	}

	// The unit contract behind the alert threshold: 5s of completion
	// time over 3000 completed I/Os and 5m of window is 1 ms await -
	// exported as ms, not as 1000 (the KSA-28 headline bug).
	load := ruleEnv{counters: map[string][]counterSeries{
		"kubusan_disk_read_bytes_total":       {{labels: dev, before: 0, after: 1e9}},
		"kubusan_disk_written_bytes_total":    {{labels: dev, before: 0, after: 0.5e9}},
		"kubusan_disk_reads_completed_total":  {{labels: dev, before: 0, after: 1500}},
		"kubusan_disk_writes_completed_total": {{labels: dev, before: 0, after: 1500}},
		"kubusan_disk_read_seconds_total":     {{labels: dev, before: 0, after: 1.5}},
		"kubusan_disk_write_seconds_total":    {{labels: dev, before: 0, after: 1.5}},
		"kubusan_disk_io_seconds_total":       {{labels: dev, before: 0, after: 90}},
	}}
	for name, want := range map[string]float64{
		"kubusan:disk_await_milliseconds":     1.0,
		"kubusan:disk_percent_busy":           30.0,
		"kubusan:disk_read_kbytes_per_second": 1e9 / 300 / 1024,
		"kubusan:disk_megabytes_per_second":   5.0,
	} {
		got := evalVector(t, prod[name], load)
		if len(got) != 1 || math.Abs(got[0].value-want) > 1e-9*math.Max(1, want) {
			t.Errorf("%s load: want %v, got %+v", name, want, got)
		}
	}
}

// Case 3 (multipath column duplicates): one LUN row per (node, wwid)
// is what the collector's dedup promises; a leaked path disk is both
// the doubling the leak alert catches and the column duplication the
// wwid join would suffer.  A LUN shared across NODES is not a leak -
// the join stays many-to-one.
func TestRuleContractMultipath(t *testing.T) {
	fixture := loadRuleExprs(t, contractRulesPath)
	leak := fixture["KubuSanMultipathPathLeak"]
	join := fixture["kubusan:disk_busy_on_inventory"]

	shared := map[string][]vecSample{ // healthy: dm parents only
		"kubusan_disk_io_seconds_total": {
			sampleOf(map[string]string{"node": "n1", "device": "dm-0", "wwid": "6001405aaa"}, 0.3),
			sampleOf(map[string]string{"node": "n2", "device": "dm-0", "wwid": "6001405aaa"}, 0.2),
			sampleOf(map[string]string{"node": "n1", "device": "dm-1", "wwid": "6001405bbb"}, 0.1),
		},
	}
	wantEmpty(t, "leak alert, deduped rows", evalVector(t, leak, ruleEnv{instants: shared}))

	leaked := map[string][]vecSample{
		"kubusan_disk_io_seconds_total": append(append([]vecSample{},
			shared["kubusan_disk_io_seconds_total"]...),
			// path disk of the same LUN leaking past the dedup.
			sampleOf(map[string]string{"node": "n1", "device": "sdb", "wwid": "6001405aaa"}, 0.15)),
	}
	fired := evalVector(t, leak, ruleEnv{instants: leaked})
	if len(fired) != 1 || fired[0].labels["node"] != "n1" ||
		fired[0].labels["wwid"] != "6001405aaa" || fired[0].value != 2 {
		t.Errorf("leak alert, path disk: want one series n1/6001405aaa value 2, got %+v", fired)
	}

	// The join's column count is the dashboard-visible symptom: with
	// deduped rows each (node, device) keeps exactly one row and the
	// cross-node share stays many-to-one, no cartesian doubling.
	inv := map[string][]vecSample{
		"kubusan_inventory_device_size_bytes": {
			sampleOf(map[string]string{"wwid": "6001405aaa", "vg": "kubusan-vg"}, 100<<30),
			sampleOf(map[string]string{"wwid": "6001405bbb", "vg": ""}, 50<<30),
		},
	}
	left := busyRows(
		sampleOf(map[string]string{"node": "n1", "device": "dm-0", "wwid": "6001405aaa"}, 10),
		sampleOf(map[string]string{"node": "n2", "device": "dm-0", "wwid": "6001405aaa"}, 8),
		sampleOf(map[string]string{"node": "n1", "device": "dm-1", "wwid": "6001405bbb"}, 4),
	)
	got := evalVector(t, join, ruleEnv{instants: mergeInstants(left, inv)})
	if len(got) != 3 {
		t.Fatalf("join, shared LUN: want one row per left row (3), got %+v", got)
	}
	for _, s := range got {
		if s.labels["wwid"] == "6001405bbb" && s.labels["vg"] != "" {
			t.Errorf("join, no fresh vg for bbb: want vg dropped, got %q", s.labels["vg"])
		}
	}

	// With the leak, the LEFT side itself carries two rows for the
	// same (node, wwid) - the table column doubles even though the
	// join still "works".  That is what the leak alert protects.
	leakedBusy := busyRows(
		sampleOf(map[string]string{"node": "n1", "device": "dm-0", "wwid": "6001405aaa"}, 10),
		sampleOf(map[string]string{"node": "n1", "device": "sdb", "wwid": "6001405aaa"}, 5),
	)
	rows := evalVector(t, join, ruleEnv{instants: mergeInstants(leakedBusy, inv)})
	n := 0
	for _, s := range rows {
		if s.labels["node"] == "n1" && s.labels["wwid"] == "6001405aaa" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("join, leaked path disk: want the doubled column (2 rows for n1/aaa), got %d: %+v", n, rows)
	}
}

// Case 4 (stale reporter): the per-node gauges export only fresh
// scans, and once EVERY node is silent the series are gone - absent()
// pages instead of the dashboards plotting last-known truth.
func TestRuleContractStaleReporter(t *testing.T) {
	fixture := loadRuleExprs(t, contractRulesPath)
	stale := fixture["KubuSanInventoryStale"]
	perNode := "kubusan_inventory_node_device_size_bytes"

	// n1 fresh, n2 past FreshWindow: the series exist (fresh n1),
	// n2 contributes nothing (the KSA-23 filter, seen through the
	// rule), and absence does not fire.
	mixed := collectorInstants(t, contractInventory(map[string]time.Duration{
		"n1": 0,
		"n2": -10 * time.Minute,
	}), true)
	wantEmpty(t, "stale alert, one fresh node", evalVector(t, stale, ruleEnv{instants: mixed}))
	counted := evalVector(t, "count by (node) ("+perNode+")", ruleEnv{instants: mixed})
	if len(counted) != 1 || counted[0].value != 1 || counted[0].labels["node"] != "n1" {
		t.Errorf("per-node rows, mixed freshness: want exactly n1 counted once, got %+v", counted)
	}

	// Every node past the window: no per-node series at all.
	silent := collectorInstants(t, contractInventory(map[string]time.Duration{
		"n1": -10 * time.Minute,
		"n2": -30 * time.Minute,
	}), true)
	if rows := silent[perNode]; len(rows) != 0 {
		t.Fatalf("silent fleet: want no %s series, got %v", perNode, rows)
	}
	fired := evalVector(t, stale, ruleEnv{instants: silent})
	if len(fired) != 1 || fired[0].value != 1 {
		t.Errorf("stale alert, silent fleet: want one series value 1, got %+v", fired)
	}
}

// Parse every shipped rule expression - production file and fixture -
// through the model, so a future expression outside the subset or a
// typo cannot silently escape the contract.
func TestRuleContractAllExpressionsParse(t *testing.T) {
	env := ruleEnv{counters: map[string][]counterSeries{}, instants: map[string][]vecSample{}}
	for _, path := range []string{prodRulesPath, contractRulesPath} {
		for name, expr := range loadRuleExprs(t, path) {
			if _, err := evalRule(expr, env); err != nil {
				t.Errorf("%s: expression %q does not parse under the model: %v", name, expr, err)
			}
		}
	}
}

// The absolute free-space marker of issue #641: the 10 GiB floor fires
// regardless of the group's percent ring (10% of a 50 GiB group is 5 GiB -
// below the floor - yet its percent alert stays quiet), and it fires per
// (node, vg) row exactly like KubuSanVGSpaceLow.
func TestRuleContractVGFreeAbsoluteLow(t *testing.T) {
	prod := loadRuleExprs(t, prodRulesPath)
	expr := prod["KubuSanVGFreeAbsoluteLow"]

	const gib = 1 << 30
	rows := map[string][]vecSample{
		"kubusan_vg_free_bytes": {
			sampleOf(map[string]string{"node": "n1", "vg": "vg0"}, 9*gib),
			sampleOf(map[string]string{"node": "n2", "vg": "vg0"}, 11*gib),
		},
	}
	fired := evalVector(t, expr, ruleEnv{instants: rows})
	if len(fired) != 1 || fired[0].labels["node"] != "n1" || fired[0].labels["vg"] != "vg0" {
		t.Errorf("want exactly the 9 GiB row firing, got %+v", fired)
	}
	// A fully free group stays quiet (no scalar/vector leak either).
	if got := evalVector(t, expr, ruleEnv{instants: map[string][]vecSample{
		"kubusan_vg_free_bytes": {sampleOf(map[string]string{"node": "n1", "vg": "vg0"}, 100*gib)},
	}}); len(got) != 0 {
		t.Errorf("want no firing on a free group, got %+v", got)
	}
}
