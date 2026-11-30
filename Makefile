GO ?= go
GOIMPORTS ?= goimports
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK ?= govulncheck
PKGS := ./...

.PHONY: all build test vet clean docs-check fmt-check lint vuln dod

all: build test

build:
	$(GO) build -trimpath $(PKGS)

test:
	$(GO) test -race -count=1 $(PKGS)

vet:
	$(GO) vet $(PKGS)

fmt-check:
	@if command -v $(GOIMPORTS) >/dev/null 2>&1; then \
	  out="$$($(GOIMPORTS) -l .)"; \
	else \
	  echo "note: $(GOIMPORTS) not found; using gofmt -l ." >&2; \
	  out="$$(gofmt -l .)"; \
	fi; \
	if [ -n "$$out" ]; then \
	  echo "unformatted files:" >&2; echo "$$out" >&2; exit 1; \
	fi
# Local pre-commit guard: conflict markers and trailing whitespace in tracked
# changes, then the same check on untracked files, which git diff cannot see
# until they are staged. The CI checkout is clean, so this is a no-op there.
	@git diff --check HEAD
	@bad="$$(git -c core.quotePath=false ls-files --others --exclude-standard | \
	while IFS= read -r f; do \
	  [ -f "$$f" ] || { \
	    echo "note: skipped untracked path git cannot scan: $$f" >&2; \
	    continue; \
	  }; \
	  git diff --no-index --check /dev/null -- "$$f"; \
	done)"; \
	if [ -n "$$bad" ]; then printf '%s\n' "$$bad" >&2; exit 1; fi

lint:
	@command -v $(GOLANGCI_LINT) >/dev/null 2>&1 || { \
	  echo "missing $(GOLANGCI_LINT); install it or set GOLANGCI_LINT" >&2; exit 1; \
	}
	$(GOLANGCI_LINT) run

vuln:
	@command -v $(GOVULNCHECK) >/dev/null 2>&1 || { \
	  echo "missing $(GOVULNCHECK); install it or set GOVULNCHECK" >&2; exit 1; \
	}
	$(GOVULNCHECK) $(PKGS)

dod: docs-check fmt-check vet lint test build vuln
	@echo "Automated definition-of-done checks passed."
	@echo "Manual checks still apply: requested behavior, clean cutover, edge"
	@echo "cases, real-provider smokes, and the public API surface."
	@echo "See docs/definition-of-done.md."

# docs-check enforces the writing-standard plumbing a reviewer would otherwise
# re-read by hand: relative links, images, and local `[label]: target` reference
# definitions resolve, no em dash (U+2014) outside a code fence, the §4 file
# caps hold, every reference document has an index entry, and docs/plans and
# docs/research stay retired. The caps and the no-em-dash rule are
# writing-standard §4 values; change them there and here together. An index
# entry counts only outside a code fence, so a fenced example proves nothing.
# The reader skips fenced and inline code, unescapes a backslash and balances
# parentheses in the destination, joins a destination that starts on the next
# line (one per line), and drops a title or an angle-bracket wrapper; a broken
# one names the file, the line, and the target. An http, https, or mailto
# target names no file. The heading slug follows GitHub: lowercase, drop
# everything but ASCII letters, digits, space, hyphen, and underscore, then
# turn spaces into hyphens. Heading text must be unique; GitHub appends -1 to
# a duplicate, and no reference file has one.
docs-check:
	@for d in docs/plans docs/research; do \
	  if [ -e "$$d" ]; then \
	    echo "$$d: retired directory recreated; work records live in issues" >&2; \
	    exit 1; \
	  fi; \
	done; \
	status=0; \
	for pair in AGENTS.md:60 README.md:250 docs/README.md:100 SECURITY.md:100; do \
	  f=$${pair%:*}; cap=$${pair#*:}; \
	  n=$$(wc -l < "$$f"); \
	  if [ "$$n" -gt "$$cap" ]; then \
	    echo "$$f: $$n lines, over the $$cap-line cap (writing standard §4)" >&2; \
	    status=1; \
	  fi; \
	done; \
	for f in $$(find docs -type f -name '*.md' | sort); do \
	  n=$$(wc -l < "$$f"); \
	  if [ "$$n" -gt 400 ]; then \
	    echo "$$f: $$n lines, over the 400-line reference cap (writing standard §4)" >&2; \
	    status=1; \
	  fi; \
	done; \
	for f in docs/*.md; do \
	  case "$$f" in docs/README.md) continue;; esac; \
	  base=$${f#docs/}; \
	  if ! awk '/^[[:space:]]*(```|~~~)/{fence=!fence; next} !fence' docs/README.md | \
	    grep -qF "]($$base)"; then \
	    echo "docs/README.md: no index entry for $$base" >&2; \
	    status=1; \
	  fi; \
	done; \
	for f in $$(find docs -mindepth 2 -type f -name '*.md' | sort); do \
	  case "$$f" in \
	    docs/architecture/*.md) base=$${f#docs/}; idx=docs/architecture.md;; \
	    *) echo "$$f: no index rule for this directory; reference pages live in docs/ and docs/architecture/" >&2; \
	       status=1; continue;; \
	  esac; \
	  if ! awk '/^[[:space:]]*(```|~~~)/{fence=!fence; next} !fence' "$$idx" | \
	    grep -qF "]($$base)"; then \
	    echo "$$idx: no index entry for $$base" >&2; \
	    status=1; \
	  fi; \
	done; \
	emdash=$$(printf '\342\200\224'); \
	for f in README.md AGENTS.md SECURITY.md CHANGELOG.md $$(find docs -type f -name '*.md' | sort); do \
	  dir=$$(dirname "$$f"); \
	  if [ $$(awk '/^[[:space:]]*(```|~~~)/{n++} END{print n%2}' "$$f") -ne 0 ]; then \
	    echo "$$f: unbalanced code fence" >&2; status=1; continue; \
	  fi; \
	  if awk '/^[[:space:]]*(```|~~~)/{fence=!fence; next} !fence' "$$f" | \
	    LC_ALL=C grep -qF -- "$$emdash"; then \
	    echo "$$f: em dash (U+2014) in prose or a table cell; write '-' (writing standard §4)" >&2; \
	    status=1; \
	  fi; \
	  links=$$(awk '/^[[:space:]]*(```|~~~)/ { fence = !fence; next } \
	  fence { next } \
	  { ln = NR; text = $$0; gsub(/`[^`]*`/, "", text); if (match(text, /^[[:space:]]{0,3}\[[^^][^]]*\]:/)) { dest = substr(text, RSTART + RLENGTH); sub(/^[[:space:]]+/, "", dest); if (dest == "" && (getline cont) > 0) { if (cont ~ /^[[:space:]]*(```|~~~)/) fence = !fence; else dest = cont } report(dest, ln) }; scan(text, ln) } \
	  function scan(s, ln,   m, from, i, n, ch, depth, dest, cont, joined, cut) { n = length(s); cut = n; from = 1; while ((m = match(substr(s, from), /!?\[[^]]*\]\(/)) > 0) { i = from + m + RLENGTH - 1; depth = 1; dest = ""; while (i <= n) { ch = substr(s, i, 1); if (ch == "\\") { dest = dest substr(s, i + 1, 1); i += 2; continue } if (ch == "(") { depth++; dest = dest ch } else if (ch == ")") { depth--; if (depth == 0) break; dest = dest ch } else dest = dest ch; i++ } if (i > n) { if (!joined && (getline cont) > 0) { if (cont ~ /^[[:space:]]*(```|~~~)/) { fence = !fence; joined = 1; from = from + m; continue } s = s " " cont; n = length(s); joined = 1; continue } from = from + m; continue } report(dest, ln + (i > cut)); from = i + 1 } } \
	  function report(dest, ln,   end) { sub(/^[[:space:]]+/, "", dest); sub(/[[:space:]]+$$/, "", dest); if (substr(dest, 1, 1) == "<") { end = index(dest, ">"); if (end > 1) dest = substr(dest, 2, end - 2) } else sub(/[[:space:]].*$$/, "", dest); if (dest != "") printf "%d %s\n", ln, dest }' "$$f") || status=1; \
	  printf '%s\n' "$$links" | while read -r ln link; do \
	    [ -n "$$link" ] || continue; \
	    case "$$link" in http://*|https://*|mailto:*) continue;; esac; \
	    anchor=; \
	    case "$$link" in \
	      '#'*) target="$$f"; path="$$f"; anchor=$${link#'#'};; \
	      *'#'*) target=$${link%%#*}; path="$$dir/$$target"; anchor=$${link#*#};; \
	      *) target="$$link"; path="$$dir/$$link";; \
	    esac; \
	    anchor=$${anchor%% *}; \
	    if [ -z "$$target" ] || [ ! -e "$$path" ]; then \
	      echo "$$f:$$ln: broken link: $$link (writing standard §4)" >&2; exit 1; \
	    fi; \
	    if [ -n "$$anchor" ]; then \
	      if ! awk '/^[[:space:]]*(```|~~~)/{fence=!fence; next} !fence' "$$path" | \
	        grep -E '^[[:space:]]{0,3}#{1,6}[[:space:]]' | \
	        sed -E 's/^[[:space:]]{0,3}#{1,6}[[:space:]]+//; s/[[:space:]]+#+$$//; s/[[:space:]]+$$//' | \
	        tr 'A-Z' 'a-z' | \
	        sed -E 's/[^a-z0-9 _-]//g; s/ /-/g' | \
	        grep -qxF "$$anchor"; then \
	        echo "$$f:$$ln: broken anchor: $$link (no such heading in $$path)" >&2; exit 1; \
	      fi; \
	    fi; \
	  done || status=1; \
	done; \
	exit $$status

clean:
	rm -rf bin
