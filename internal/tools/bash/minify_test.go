package bash

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// TestCompactJSON protects the lossless JSON rewrite: whitespace goes, number formatting stays, JSON lines stay one record per line, and output that is only partly JSON stays unchanged.
func TestCompactJSON(t *testing.T) {
	pretty := "{\n  \"name\": \"a b\",\n  \"items\": [\n    1,\n    2.50\n  ]\n}\n"
	if got := compactJSON(pretty, 0); got != `{"name":"a b","items":[1,2.50]}`+"\n" {
		t.Fatalf("%q", got)
	}
	ndjson := "{\"a\": 1}\n\n[ 2, 3 ]\n"
	if got := compactJSON(ndjson, 0); got != "{\"a\":1}\n\n[2,3]\n" {
		t.Fatalf("%q", got)
	}
	for _, unchanged := range []string{"{\"a\": 1}\nnot json\n", "plain text\n", "42\n", "{broken"} {
		if got := compactJSON(unchanged, 0); got != unchanged {
			t.Errorf("compactJSON(%q) = %q", unchanged, got)
		}
	}
}

// FuzzTransforms protects that every transform is deterministic and keeps valid UTF-8, that compacting never changes the JSON value, and that the lossy rewrites always leave valid JSON.
func FuzzTransforms(f *testing.F) {
	for _, seed := range []string{"{\n \"a\": [1, 2]\n}\n", "{\"a\":1}\n{\"b\":2}\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		for _, transform := range Transforms {
			got := transform.Apply(input)
			if got != transform.Apply(input) {
				t.Fatalf("%s is not deterministic for %q", transform.Name, input)
			}
			if utf8.ValidString(input) && !utf8.ValidString(got) {
				t.Fatalf("%s made %q invalid UTF-8: %q", transform.Name, input, got)
			}
		}
		for _, width := range []int{0, 1, jsonWidth} {
			got := compactJSON(input, width)
			if got == input {
				continue
			}
			var before, after any
			if json.Unmarshal([]byte(input), &before) == nil && (json.Unmarshal([]byte(got), &after) != nil || !reflect.DeepEqual(before, after)) {
				t.Fatalf("compactJSON at width %d changed the value of %q to %q", width, input, got)
			}
		}
		if json.Valid([]byte(input)) {
			laid := compactJSON(input, 1)
			for _, keep := range []int{0, 1, 3} {
				if got := shortenStrings(laid, keep); !json.Valid([]byte(got)) || (utf8.ValidString(input) && !utf8.ValidString(got)) {
					t.Fatalf("shortenStrings(%q, %d) = %q is not valid", laid, keep, got)
				}
			}
			var compact bytes.Buffer
			if json.Compact(&compact, []byte(input)) == nil {
				if got := dropURLs(compact.String()); !json.Valid([]byte(got)) {
					t.Fatalf("dropURLs(%q) = %q is not valid JSON", compact.String(), got)
				}
			}
			// Only objects and arrays count as JSON output; a bare number with blank lines is text.
			for _, fitTransform := range FitTransforms {
				if !isJSON(laid) {
					break
				}
				if got := fitTransform.Apply(laid, func(string) bool { return false }); !json.Valid([]byte(got)) || (utf8.ValidString(input) && !utf8.ValidString(got)) {
					t.Fatalf("%s turned %q into %q", fitTransform.Name, laid, got)
				}
			}
		}
	})
}

// TestExactBytes protects the decision to leave output alone when it may be bytes the model acts on: file viewers, diffs, opaque wrappers and anything the command reader cannot follow count as exact.
func TestExactBytes(t *testing.T) {
	for _, testCase := range []struct {
		command string
		exact   bool
	}{
		{`curl -s https://api.example.com/items`, false},
		{`curl -s api | jq .`, false},
		{`cat items.json | jq .items`, false},
		{`kubectl get pods -o json 2>&1`, false},
		{`cd web && npm ls --json`, false},
		{`FOO=1 go test -json ./...`, false},
		{`gh api repos/a/b > /dev/null; gh api repos/a/b`, false},
		{`echo "a | cat"`, false},
		{`echo 'x; cat y'`, false},
		{`npm view x --json # not cat`, false},
		{`git log --oneline -n 5`, false},
		{`git -C repo status --porcelain`, false},
		{`cat package.json`, true},
		{`/bin/cat package.json`, true},
		{`curl -s api | cat`, true},
		{`head -n 50 a.json`, true},
		{`sed -n 1,40p main.go`, true},
		{`awk 'NR<10' data.json`, true},
		{`grep -n name package.json`, true},
		{`cd web && cat tsconfig.json`, true},
		{`cat a.json; echo done`, true},
		{`cat a.json && true`, true},
		{`true || cat a.json`, true},
		{`cat a.json & wait`, true},
		{`2>/dev/null cat a.json`, true},
		{`LANG=C diff -u a b`, true},
		{`git diff`, true},
		{`git -C repo show HEAD:a.json`, true},
		{`git --no-pager log -p -n 1`, true},
		{`git log -L 1,5:a.go`, true},
		{`git stash show -p`, true},
		{`git blame a.go`, true},
		{`xxd file.bin`, true},
		{`echo "unbalanced`, true},
		{`echo 'unbalanced`, true},
		{`echo $(cat a.json)`, true},
		{"echo `cat a.json`", true},
		{`echo "$(cat a.json)"`, true},
		{`(cat a.json)`, true},
		{`{ cat a.json; }`, true},
		{`jq . <<EOF`, true},
		{`f() { cat a; }; f`, true},
		{`eval "cat a.json"`, true},
		{`bash -c 'cat a.json'`, true},
		{`xargs cat < list`, true},
		{`time cat a.json`, true},
		{`for f in *.json; do jq . "$f"; done`, true},
	} {
		if got := exactBytes(testCase.command); got != testCase.exact {
			t.Errorf("exactBytes(%q) = %t, want %t", testCase.command, got, testCase.exact)
		}
	}
}

// within is the check Minify receives for a limit of o200k tokens.
func within(limit int) func(string) bool {
	return func(text string) bool { return tokens.Within(tokens.O200k, text, limit) }
}

// TestMinify protects the lossless stage end to end: JSON is compacted with one record per line and reports what was applied, while viewers, short output and unrecognised text stay unchanged.
func TestMinify(t *testing.T) {
	pretty := "{\n  \"items\": [\n" + strings.Repeat("    {\"name\": \"item\", \"size\": 12},\n", 40) + "    {}\n  ]\n}\n"
	got, minification := Minify("curl -s api/items", pretty, within(4096))
	if minification == nil || len(minification.Transforms) != 1 || minification.Transforms[0] != (core.AppliedTransform{Name: "json", Version: 2}) || minification.Bytes != len(pretty) || minification.MinifiedBytes != len(got) || len(got) >= len(pretty) {
		t.Fatal(minification, got)
	}
	if !strings.HasPrefix(got, "{\"items\":[\n{\"name\":\"item\",\"size\":12},\n") || !strings.HasSuffix(got, ",\n{}\n]}\n") {
		t.Fatalf("records must sit one per line: %q", got)
	}
	for _, testCase := range []struct{ command, text string }{
		{"cat items.json", pretty},
		{"curl -s api/items", pretty[:500] + "\n"},
		{"go test ./...", strings.Repeat("ok  \tpkg\t0.1s\n", 100)},
	} {
		if got, minification := Minify(testCase.command, testCase.text, within(4096)); got != testCase.text || minification != nil {
			t.Errorf("Minify(%q) changed the output: %v", testCase.command, minification)
		}
	}
}

// TestMinifyCollapsesWhitespace protects the whitespace transform for text output.
func TestMinifyCollapsesWhitespace(t *testing.T) {
	text := strings.Repeat("building  \n\n\n\n", 100)
	got, minification := Minify("make", text, within(4096))
	if minification == nil || len(minification.Transforms) != 1 || minification.Transforms[0].Name != "whitespace" || got != strings.Repeat("building\n\n", 100) {
		t.Fatal(minification, got)
	}
}

// TestMinifyFitsOnlyOverTheLimit protects the rule that lossy transforms only run when the excerpt would be cut anyway, that they keep as much as the limit allows, and that an error line survives folding.
func TestMinifyFitsOnlyOverTheLimit(t *testing.T) {
	var records []string
	for i := 0; i < 20; i++ {
		records = append(records, fmt.Sprintf(`{"id":%d,"body":%q}`, i, strings.Repeat("long text ", 200)))
	}
	data := "[" + strings.Join(records, ",") + "]\n"
	if got, minification := Minify("gh api issues", data, within(2*len(data))); len(minification.Transforms) != 1 || !strings.Contains(got, strings.Repeat("long text ", 200)) {
		t.Fatalf("strings shortened under the limit: %v", minification)
	}
	got, minification := Minify("gh api issues", data, within(3000))
	if len(minification.Transforms) != 2 || minification.Transforms[1] != (core.AppliedTransform{Name: "strings", Version: 3}) || tokens.Count(tokens.O200k, got) > 3000 || !json.Valid([]byte(got)) {
		t.Fatal(minification, tokens.Count(tokens.O200k, got))
	}
	if !strings.Contains(got, `"id":19,`) || !omittedSize.MatchString(got) {
		t.Fatalf("every record must stay, with shortened bodies: %q", got[:300])
	}
	// The longest step that fits is used, so values keep as much as the limit allows.
	if !strings.Contains(got, strings.Repeat("long text ", 25)) {
		t.Fatalf("shortened more than needed: %q", got[:300])
	}

	log := ""
	for i := 0; i < 3000; i++ {
		log += fmt.Sprintf("GET /api/items/%d 200 %dms\n", i, i%7)
	}
	log += "error: upstream closed\n"
	got, minification = Minify("./serve", log, within(4096))
	if minification == nil || minification.Transforms[len(minification.Transforms)-1].Name != "repeats" || !strings.Contains(got, "similar lines]") || !strings.HasSuffix(got, "error: upstream closed\n") {
		t.Fatal(minification, got)
	}
	if got, _ := Minify("./serve", log[:8000], within(4096)); strings.Contains(got, "similar lines]") {
		t.Fatal("lines folded under the limit")
	}
}

// TestLayoutJSON protects the array layout (one element per line, objects on one line, brackets inside strings ignored) and that arrays under the width stay on one line.
func TestLayoutJSON(t *testing.T) {
	for _, testCase := range []struct{ input, want string }{
		{`[{"a":1},{"b":[1,2]}]`, "[\n{\"a\":1},\n{\"b\":[1,2]}\n]"},
		{`{"total":2,"items":[{"a":1},{"a":2}]}`, "{\"total\":2,\"items\":[\n{\"a\":1},\n{\"a\":2}\n]}"},
		{`{"a":{"b":"c"},"d":[]}`, `{"a":{"b":"c"},"d":[]}`},
		{`[[1,2],[3]]`, "[\n[1,2],\n[3]\n]"},
		{`[1]`, `[1]`},
		{`["x,]\"[",{"k}":"{"}]`, "[\n\"x,]\\\"[\",\n{\"k}\":\"{\"}\n]"},
	} {
		if got := layoutJSON(testCase.input, 1); got != testCase.want {
			t.Errorf("layoutJSON(%s) = %q, want %q", testCase.input, got, testCase.want)
		}
	}
	small := `[{"a":1},{"a":2}]`
	if got := layoutJSON(small, 1024); got != small {
		t.Fatalf("an array under the width must stay on one line: %q", got)
	}
}

// omittedSize matches the note that replaces the end of a shortened string or the middle of a cut output, but not the one for a URL.
var omittedSize = regexp.MustCompile(`(bytes?|[KMG]iB) omitted`)

// TestShortenStrings protects that long values are cut with a note inside the quotes, keys stay whole, and a cut never splits an escape or a multi-byte character.
func TestShortenStrings(t *testing.T) {
	long := strings.Repeat("a", 100)
	for _, testCase := range []struct {
		input string
		keep  int
		want  string
	}{
		{`{"` + long + `":"` + long + `"}`, 10, `{"` + long + `":"aaaaaaaaaa... [90 bytes omitted]"}`},
		{`["short"]`, 1, `["short"]`},
		// The cut moves back before an escape or a multi-byte character instead of splitting it.
		{`["aaaaaaaaé` + long + `"]`, 10, `["aaaaaaaaé... [100 bytes omitted]"]`},
		{`["aaaaaaaaa\"` + long + `"]`, 10, `["aaaaaaaaa... [102 bytes omitted]"]`},
		{`["aaaaaaaaaé` + long + `"]`, 10, `["aaaaaaaaa... [102 bytes omitted]"]`},
		{`["` + strings.Repeat("a", 3082) + `"]`, 10, `["aaaaaaaaaa... [3.0 KiB omitted]"]`},
	} {
		got := shortenStrings(testCase.input, testCase.keep)
		if got != testCase.want || !json.Valid([]byte(got)) {
			t.Errorf("shortenStrings(%s, %d) = %s, want %s", testCase.input, testCase.keep, got, testCase.want)
		}
	}
}

// FuzzExactBytes protects that the command reader is deterministic and never misses a viewer appended as its own pipeline.
func FuzzExactBytes(f *testing.F) {
	for _, seed := range []string{"cat a | jq .", `echo "a\"b" && git diff`, "x 2>&1 | tail -n 5", "a='b\nc'; d"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, command string) {
		first := exactBytes(command)
		if again := exactBytes(command); again != first {
			t.Fatal("not deterministic")
		}
		// A viewer appended as its own pipeline is always seen, unless the reader gave up.
		if !exactBytes(command + "\ncat file") {
			if _, ok := split(command); ok && !strings.ContainsAny(command, `\'"`) {
				t.Fatalf("missed a trailing cat after %q", command)
			}
		}
	})
}

// TestDropURLs protects which members are removed (link fields named url or *_url at any depth), which keep their key with a marker (other URL valued members) and which stay (array elements, text that merely mentions a URL, other schemes).
func TestDropURLs(t *testing.T) {
	for _, testCase := range []struct{ input, want string }{
		{`{"id":1,"url":"https://a/1","html_url":"http://b/1","name":"x"}`, `{"id":1,"name":"x"}`},
		{`{"url":"https://a"}`, `{}`},
		{`{"user":{"login":"a","avatar_url":"https://a"},"links":["https://a","https://b"]}`, `{"user":{"login":"a"},"links":["https://a","https://b"]}`},
		{`{"note":"see https://a","ftp":"ftp://a"}`, `{"note":"see https://a","ftp":"ftp://a"}`},
		{`[{"url":"https://a"},{"url":"https://b","k":1}]`, `[{},{"k":1}]`},
		{`{"endpoint":"https://a","redirect_uri":"http://b","host":"a"}`, `{"endpoint":"[URL omitted]","redirect_uri":"[URL omitted]","host":"a"}`},
	} {
		if got := dropURLs(testCase.input); got != testCase.want || !json.Valid([]byte(got)) {
			t.Errorf("dropURLs(%s) = %s, want %s", testCase.input, got, testCase.want)
		}
	}
}

// TestFitTransformsKeepJSONForm protects that lossy rewrites keep the layout of the input (laid out array or JSON lines) and leave plain text unchanged.
func TestFitTransformsKeepJSONForm(t *testing.T) {
	var records []string
	for i := 0; i < 400; i++ {
		records = append(records, fmt.Sprintf(`{"id":%d,"url":"https://api.example.com/items/%d","name":"item %d"}`, i, i, i))
	}
	laid := compactJSON("["+strings.Join(records, ",")+"]\n", jsonWidth)
	got := fitURLs(laid, nil)
	if !strings.HasPrefix(got, "[\n{\"id\":0,\"name\":\"item 0\"},\n") || !strings.HasSuffix(got, "]\n") || !json.Valid([]byte(got)) {
		t.Fatalf("%q", got[:80])
	}
	ndjson := strings.Join(records, "\n") + "\n"
	if got := fitURLs(ndjson, nil); strings.Count(got, "\n") != 400 || strings.Contains(got, "https://") {
		t.Fatalf("JSON lines must stay one record per line: %q", got[:80])
	}
	if text := "id url https://a\n"; fitURLs(text, nil) != text || fitStrings(text, within(1)) != text {
		t.Fatal("text output must stay unchanged")
	}
}

// TestLossyJSONKeepsWhatMatters protects the two cases where shortening JSON output used to lose what the reader needed: URL valued settings such as an ingress annotation, and the output of a failing test in `go test -json` lines.
func TestLossyJSONKeepsWhatMatters(t *testing.T) {
	t.Run("ingress URL keys", func(t *testing.T) {
		var items []string
		for index := 0; index < 60; index++ {
			items = append(items, fmt.Sprintf(`{"metadata":{"name":"site-%d","annotations":{"nginx.ingress.kubernetes.io/auth-url":"https://auth.example.com/oauth2/auth/%d","kubectl.kubernetes.io/last-applied-configuration":"%s"}},"spec":{"rules":[{"host":"site-%d.example.com"}]}}`, index, index, strings.Repeat("x", 300), index))
		}
		data := `{"apiVersion":"v1","kind":"List","items":[` + strings.Join(items, ",") + "]}\n"
		got, _ := Minify("kubectl get ingress -o json", data, within(tokens.Count(tokens.O200k, data)/5))
		if strings.Count(got, `"nginx.ingress.kubernetes.io/auth-url":"[URL omitted]"`) != 60 || !json.Valid([]byte(got)) {
			t.Fatalf("the URL keys must stay with a marker: %.300s", got)
		}
	})
	t.Run("failing test output", func(t *testing.T) {
		var lines []string
		for index := 0; index < 200; index++ {
			name := fmt.Sprintf("TestPass%d", index)
			lines = append(lines,
				fmt.Sprintf(`{"Action":"run","Package":"example/p","Test":"%s"}`, name),
				fmt.Sprintf(`{"Action":"output","Package":"example/p","Test":"%s","Output":"    log line %d %s\n"}`, name, index, strings.Repeat("some words ", 12)),
				fmt.Sprintf(`{"Action":"pass","Package":"example/p","Test":"%s"}`, name))
		}
		failure := "    broken_test.go:12: want the answer to be 42, got 41 " + strings.Repeat("z", 80) + "\\n"
		lines = append(lines,
			`{"Action":"run","Package":"example/p","Test":"TestBroken"}`,
			`{"Action":"output","Package":"example/p","Test":"TestBroken","Output":"`+failure+`"}`,
			`{"Action":"fail","Package":"example/p","Test":"TestBroken"}`)
		data := strings.Join(lines, "\n") + "\n"
		got, _ := Minify("go test -json ./...", data, within(tokens.Count(tokens.O200k, data)*9/10))
		if !strings.Contains(got, failure) || !omittedSize.MatchString(got) {
			t.Fatalf("the failing output must stay whole while passing lines are shortened: %.300s", got[len(got)-600:])
		}
	})
}

// TestMinifyModeLosslessAndOff verifies that lossless mode compacts JSON without shortening strings or dropping URL fields even when over budget, and off mode returns text unchanged.
func TestMinifyModeLosslessAndOff(t *testing.T) {
	longBody := strings.Repeat("important-payload-", 40)
	var items []string
	for index := 0; index < 30; index++ {
		items = append(items, fmt.Sprintf("  {\n    \"id\": %d,\n    \"html_url\": \"https://example.com/item/%d\",\n    \"body\": \"%s\"\n  }", index, index, longBody))
	}
	pretty := "[\n" + strings.Join(items, ",\n") + "\n]\n"

	// Auto mode applies lossy transforms when over budget.
	autoOut, autoInfo, _ := MinifyMode("gh api issues", pretty, MinifyAuto, within(500))
	if autoInfo == nil || !omittedSize.MatchString(autoOut) || strings.Contains(autoOut, `"html_url"`) {
		t.Fatalf("expected auto mode to shorten strings and drop url fields: info=%v out=%.300s", autoInfo, autoOut)
	}

	// Lossless mode compacts JSON whitespace but keeps every string and URL field intact.
	losslessOut, losslessInfo, _ := MinifyMode("gh api issues", pretty, MinifyLossless, within(500))
	if losslessInfo == nil || len(losslessInfo.Transforms) != 1 || losslessInfo.Transforms[0].Name != "json" {
		t.Fatalf("expected only lossless json transform, got %+v", losslessInfo)
	}
	if omittedSize.MatchString(losslessOut) || strings.Contains(losslessOut, "[URL omitted]") {
		t.Fatalf("lossless mode must never shorten strings or drop URLs: %.300s", losslessOut)
	}
	if strings.Count(losslessOut, longBody) != 30 || strings.Count(losslessOut, `"html_url":"https://example.com/item/`) != 30 {
		t.Fatalf("lossless mode lost payload data: %.300s", losslessOut)
	}

	// Off mode returns text unchanged.
	offOut, offInfo, _ := MinifyMode("gh api issues", pretty, MinifyOff, within(500))
	if offOut != pretty || offInfo != nil {
		t.Fatalf("off mode changed text: info=%v", offInfo)
	}
}
