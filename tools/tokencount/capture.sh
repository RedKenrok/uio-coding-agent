#!/bin/sh
# Captures the output corpus that tokencount measures. Run it from the repository root.
#
# Each command runs the way uio's Bash tool runs it: stdin is /dev/null and stdout and stderr
# share one pipe. Many tools print differently on a terminal, so a corpus captured in an
# interactive shell would measure output the model never receives.
#
# The commands fetch public data only. Scratch and home directory paths and the account name
# are replaced with placeholders so the fixtures can be committed.
#
# Names given as arguments capture only those fixtures, so new ones can be added without
# capturing the others again, because their content changes over time.
set -eu

repo=$(pwd)
out="$repo/tools/tokencount/testdata/corpus"
scratch=$(mktemp -d)
account=$(id -un)
wanted="$*"
trap 'rm -rf "$scratch"' EXIT
mkdir -p "$out"

capture() {
	name=$1
	shift
	if [ -n "$wanted" ] && ! printf ' %s ' "$wanted" | grep -q " $name "; then
		return 0
	fi
	# A failing command is part of the corpus, for example a build error.
	(cd "$scratch/work" && "$@") </dev/null >"$scratch/raw" 2>&1 || true
	sed -e "s|$scratch|/tmp/scratch|g" -e "s|$HOME|/home/user|g" -e "s/$account/user/g" "$scratch/raw" >"$out/$name.out"
	printf '%s: %s bytes\n' "$name" "$(wc -c <"$out/$name.out" | tr -d ' ')"
}

mkdir -p "$scratch/work"
capture git-clone-progress git clone --progress https://github.com/golang/example.git example
capture git-log-stat git -C example log --stat -n 40
capture ls-recursive ls -lR example
capture find-files find example -not -path '*/.git/*'
capture go-test-verbose sh -c "cd '$repo' && go test -count=1 -v ./internal/..."
capture go-test-failure sh -c "cd example/hello && sed -i.bak 's/Hello/Goodbye/' reverse/reverse_test.go 2>/dev/null; go test -count=1 ./... ; true"
capture go-build-error sh -c "mkdir -p broken && cd broken && printf 'module broken\n\ngo 1.22\n' >go.mod && printf 'package main\n\nfunc main() {\n\tx := 1\n\tundefined()\n\tvar s string = 2\n}\n' >main.go && go build ./..."
# A private module cache makes go download every module again instead of printing nothing.
capture go-mod-download sh -c "cd example && GOMODCACHE='$scratch/modcache' GOFLAGS=-modcacherw go mod download -x all"
capture npm-install sh -c "mkdir -p app && cd app && npm init -y >/dev/null && npm install --no-fund --no-audit --loglevel=http express@4"
capture npm-ls-json sh -c "cd app && npm ls --all --json"
capture curl-download curl -L -o /dev/null https://proxy.golang.org/golang.org/x/text/@v/v0.20.0.zip
capture curl-json-repo curl -s https://api.github.com/repos/golang/go
capture curl-json-issues curl -s 'https://api.github.com/repos/golang/go/issues?per_page=30&state=closed'
capture curl-json-tags curl -s 'https://api.github.com/repos/golang/go/tags?per_page=100'

# Deeply nested JSON. A Cargo workspace whose members depend on each other and on crates.io.
capture cargo-metadata sh -c "mkdir -p ws/app/src ws/util/src && cd ws &&
printf '[workspace]\nmembers = [\"app\", \"util\"]\nresolver = \"2\"\n' >Cargo.toml &&
printf '[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\nutil = { path = \"../util\" }\nserde = { version = \"1\", features = [\"derive\"] }\nanyhow = \"1\"\n' >app/Cargo.toml &&
printf 'fn main() {}\n' >app/src/main.rs &&
printf '[package]\nname = \"util\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\nregex = \"1\"\n' >util/Cargo.toml &&
printf '' >util/src/lib.rs &&
cargo metadata --format-version 1 --quiet"

# A plan with nested modules, using only the built-in terraform_data resource so no provider is downloaded. Terraform runs from its container image.
capture terraform-show-json sh -c "mkdir -p tf/modules/service tf/modules/app && cd tf &&
printf 'variable \"name\" { type = string }\nvariable \"ports\" { type = list(number) }\nresource \"terraform_data\" \"service\" {\n  input = { name = var.name, ports = var.ports, health = { path = \"/health\", interval = 10 } }\n}\noutput \"id\" { value = terraform_data.service.id }\n' >modules/service/main.tf &&
printf 'variable \"environment\" { type = string }\nmodule \"service\" {\n  source   = \"../service\"\n  for_each = { web = [80, 443], api = [8080], worker = [] }\n  name     = \"\${var.environment}-\${each.key}\"\n  ports    = each.value\n}\nresource \"terraform_data\" \"release\" {\n  input = { environment = var.environment, services = keys(module.service) }\n}\n' >modules/app/main.tf &&
printf 'module \"staging\" {\n  source      = \"./modules/app\"\n  environment = \"staging\"\n}\nmodule \"production\" {\n  source      = \"./modules/app\"\n  environment = \"production\"\n}\nresource \"terraform_data\" \"dns\" {\n  input = { zone = \"example.com\", records = [\"staging\", \"production\"] }\n}\n' >main.tf &&
docker pull -q hashicorp/terraform:latest >/dev/null &&
docker run --rm -v \"\$PWD:/work\" -w /work hashicorp/terraform:latest init -input=false >/dev/null &&
docker run --rm -v \"\$PWD:/work\" -w /work hashicorp/terraform:latest plan -input=false -out=plan.out >/dev/null &&
docker run --rm -v \"\$PWD:/work\" -w /work hashicorp/terraform:latest show -json plan.out"

# Tables, progress and build logs for the transform candidates in candidates.go.
capture ls-long ls -l "$repo/internal/store"
capture make-failure sh -c "mkdir -p makefail && cd makefail &&
printf 'all: generate build test\n\ngenerate:\n\tprintf \"package main\\\\n\\\\nfunc main() { undefined() }\\\\n\" >main.go\n\tprintf \"module makefail\\\\n\\\\ngo 1.22\\\\n\" >go.mod\n\nbuild:\n\tgo vet ./...\n\tgo build -o app .\n\ntest:\n\tgo test ./...\n' >Makefile && make"
# A private CARGO_HOME makes cargo download and compile every dependency, as a first build does.
capture cargo-build sh -c "mkdir -p build/src && cd build &&
printf '[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\nserde = { version = \"1\", features = [\"derive\"] }\nregex = \"1\"\nanyhow = \"1\"\n' >Cargo.toml &&
printf 'fn main() { let unused = 1; }\n' >src/main.rs &&
CARGO_HOME='$scratch/cargo-home' cargo build"
# The pulled image is removed again when it was not there before. Only containers this script starts are listed, never the user's own.
capture docker-pull sh -c "present=\$(docker images -q redis:7.4.2-alpine); docker pull redis:7.4.2-alpine; status=\$?; [ -n \"\$present\" ] || docker rmi redis:7.4.2-alpine >/dev/null 2>&1; exit \$status"
capture docker-ps sh -c "for name in web cache worker; do docker run -d --name uio-capture-\$name alpine:latest sleep 600 >/dev/null; done; docker run --name uio-capture-done alpine:latest true >/dev/null; docker ps -a --filter name=uio-capture- ; docker rm -f uio-capture-web uio-capture-cache uio-capture-worker uio-capture-done >/dev/null"

# Go and npm output in the forms agents read most: JSON lines from go test, a module listing of concatenated JSON objects, npm's outdated table and a failing node test run.
capture go-test-json sh -c "mkdir -p gojson && cd gojson && printf 'module gojson\n\ngo 1.22\n' >go.mod &&
printf 'package gojson\n\nimport \"testing\"\n\nfunc TestPasses(t *testing.T) {}\n\nfunc TestFails(t *testing.T) {\n\tt.Log(\"checking the total\")\n\tt.Fatalf(\"total = %%d, want %%d\", 6, 7)\n}\n\nfunc TestSkipped(t *testing.T) { t.Skip(\"needs a database\") }\n' >gojson_test.go &&
go test -json ./..."
capture go-list-modules sh -c "cd '$repo' && go list -m -json all"
capture npm-outdated sh -c "mkdir -p outdated && cd outdated && npm init -y >/dev/null && npm install --no-fund --no-audit --silent express@4.17.0 lodash@4.17.0 dayjs@1.10.0 >/dev/null 2>&1 && npm outdated"
capture npm-test-failure sh -c "mkdir -p nodetest/test && cd nodetest && npm init -y >/dev/null && npm pkg set scripts.test='node --test' >/dev/null &&
printf 'const test = require(\"node:test\");\nconst assert = require(\"node:assert\");\n\ntest(\"adds\", () => assert.strictEqual(1 + 1, 2));\ntest(\"groups by month\", () => assert.deepStrictEqual({ \"2026-15\": 2 }, { \"2026-01\": 2 }));\ntest(\"rounds\", { skip: \"not ready\" }, () => {});\n' >test/index.test.js && npm test"

# XML and HTML for the markup transform: a JUnit report from the Node test runner, whose failure element holds an indented stack trace, a Maven POM with comments, a GitHub release feed, a sitemap indented with tabs, a property list (macOS only) and two HTML pages, one written by hand and one generated by a site framework.
capture xml-junit sh -c "mkdir -p junit/test && cd junit &&
printf 'const test = require(\"node:test\");\nconst assert = require(\"node:assert\");\n\ntest(\"adds\", () => assert.strictEqual(1 + 1, 2));\ntest(\"groups by month\", () => assert.deepStrictEqual({ \"2026-15\": 2 }, { \"2026-01\": 2 }));\ntest(\"rounds\", { skip: \"not ready\" }, () => {});\n' >test/index.test.js && node --test --test-reporter=junit"
capture xml-maven-pom curl -s https://repo1.maven.org/maven2/org/apache/commons/commons-lang3/3.17.0/commons-lang3-3.17.0.pom
capture xml-atom-releases curl -s https://github.com/golang/go/releases.atom
capture xml-sitemap curl -s https://www.sitemaps.org/sitemap.xml
if [ "$(uname)" = Darwin ]; then
	capture xml-plist plutil -convert xml1 -o - /System/Applications/Calculator.app/Contents/Info.plist
fi
capture html-handwritten curl -s https://www.gnu.org/software/make/
capture html-generated curl -s https://go.dev/doc/

# Kubernetes objects from a local kind cluster with one deployment of three replicas. KIND names the kind command; the cluster is created only when one of these fixtures is wanted and is deleted afterwards.
kubernetes_wanted=false
for name in kubectl-pods-json kubectl-deployment-json kubectl-get-pods; do
	if [ -z "$wanted" ] || printf ' %s ' "$wanted" | grep -q " $name "; then
		kubernetes_wanted=true
	fi
done
if [ "$kubernetes_wanted" = true ]; then
	kind=${KIND:-kind}
	$kind create cluster --name uio-capture --wait 120s >/dev/null 2>&1
	trap '$kind delete cluster --name uio-capture >/dev/null 2>&1; rm -rf "$scratch"' EXIT
	# The resources are set before the deployment is created, so one rollout makes the pods and none are left shutting down.
	kubectl create deployment web --image=nginx:1.27 --replicas=3 --dry-run=client -o yaml |
		kubectl set resources --local -f - --requests=cpu=50m,memory=32Mi --limits=memory=64Mi -o yaml |
		kubectl --context kind-uio-capture apply -f - >/dev/null
	kubectl --context kind-uio-capture rollout status deployment web --timeout=180s >/dev/null
	capture kubectl-pods-json kubectl --context kind-uio-capture get pods -o json
	capture kubectl-deployment-json kubectl --context kind-uio-capture get deployment web -o json
	capture kubectl-get-pods kubectl --context kind-uio-capture get pods -A -o wide
fi
