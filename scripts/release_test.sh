#!/usr/bin/env bash
# Tests scripts/release.sh with the real git-cliff and gh, against local repositories and a fake
# GitHub API (testdata/fake_github.py). Nothing leaves this machine.
# Run: scripts/release_test.sh   (needs git-cliff, gh and python3 on PATH)
#
# The test repositories stay in a temporary directory, printed at the end.
set -euo pipefail

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
fails=0 n=0 checkouts=0 name=setup server=
trap '[[ -z "$server" ]] || kill "$server"' EXIT

fail() { echo "FAIL: $name: $*" >&2; fails=$((fails + 1)); }
is() { [[ "$2" == "$3" ]] || fail "$1 is '$2', want '$3'"; }
has() { grep -qF -- "$2" "$1" || { fail "missing: $2, in:"; cat "$1" >&2; }; }
lacks() { if grep -qF -- "$2" "$1"; then fail "unexpected: $2"; fi; }

# No user or CI settings, and no route to the real GitHub: every request goes to the fake API.
for v in $(env | sed -n 's/^\(GIT_[A-Z_0-9]*\|GITHUB_[A-Z_]*\|GH_[A-Z_]*\)=.*/\1/p'); do unset "$v"; done
unset http_proxy https_proxy HTTPS_PROXY all_proxy ALL_PROXY no_proxy NO_PROXY
python3 -I "$SRC/scripts/testdata/fake_github.py" "$TMP/api" & server=$!
for _ in $(seq 50); do [[ -s "$TMP/api/port" ]] && break; sleep 0.1; done
HTTP_PROXY="http://127.0.0.1:$(<"$TMP/api/port")"
export HTTP_PROXY GH_HOST=github.localhost GH_TOKEN=fake GH_ENTERPRISE_TOKEN=fake GH_CONFIG_DIR="$TMP/gh"
export GITHUB_REPOSITORY=owner/repo GIT_CONFIG_GLOBAL="$TMP/gitconfig" GIT_CONFIG_NOSYSTEM=1 HOME="$TMP"
git config --global user.name Test
git config --global user.email test@example.com
git config --global init.defaultBranch main
git config --global advice.detachedHead false

commit() { git commit -q --allow-empty -m "$1" ${2:+-m "$2"}; }
revert() { commit "${2:-Revert} \"$(git show -s --format=%s "$1")\"" "This reverts commit $(git rev-parse "$1")."; }

# A repository whose last release is v0.4.0, with "feat: old" in it. Leaves us in it.
new_repo() {
  name=$1 n=$((n + 1))
  mkdir "$TMP/$n"
  git init -q --bare "$TMP/$n/remote.git"
  git clone -q "$TMP/$n/remote.git" "$TMP/$n/repo" 2>/dev/null
  cd "$TMP/$n/repo"
  mkdir -p .github/release scripts
  cp "$SRC/.github/release/cliff.toml" .github/release/
  cp "$SRC/scripts/release.sh" scripts/
  echo "## [0.4.0] old entry" > CHANGELOG.md
  git add .
  commit "feat: old"
  git tag v0.4.0
}

# prepare <version or "none"> [--dry-run]: checks the version; the notes are then in $NOTES.
prepare() {
  NOTES="$TMP/$n/out/notes.md"
  if scripts/release.sh prepare "$TMP/$n/out" ${2:+"$2"} >"$TMP/$n/log" 2>&1; then
    is version "$(<"$TMP/$n/out/version")" "$1"
  else
    is version none "$1"
    has "$TMP/$n/log" "No release is due"
  fi
}

### The next version and its notes

new_repo "feature and fix"
commit "feat: a thing"; commit "fix(web): a bug (#12)"; commit "docs: words"; commit "not conventional"
prepare 0.5.0
grep -Eq '^## \[0\.5\.0\]\(https://github.com/a5m0/ipmi-connect/compare/v0\.4\.0\.\.\.v0\.5\.0\) \([0-9-]{10}\)$' "$NOTES" || fail "heading: $(head -n 1 "$NOTES")"
has "$NOTES" "### Features"
has "$NOTES" "* a thing (["
has "$NOTES" "* **web:** a bug ([#12](https://github.com/a5m0/ipmi-connect/pull/12)) (["
lacks "$NOTES" words
lacks "$NOTES" "Other Changes"
lacks "$NOTES" "BREAKING"

new_repo "fix only"; commit "fix: a"; prepare 0.4.1
new_repo "perf only"; commit "perf: a"; prepare 0.4.1; has "$NOTES" "### Performance Improvements"
new_repo "nothing since the tag"; prepare none
new_repo "nothing to release"; commit "docs: a"; commit "chore: b"; commit "ci: c"; prepare none

new_repo "dry run, nothing to release"; commit "docs: a"; prepare 0.4.1-dry-run --dry-run
has "$NOTES" "No release is due since v0.4.0"; prepare none
new_repo "dry run, release due"; commit "feat: a"; prepare 0.5.0 --dry-run; has "$NOTES" "* a (["

new_repo "breaking feature"; commit "feat(api)!: new flags"; prepare 1.0.0
has "$NOTES" "### ⚠ BREAKING CHANGES"; has "$NOTES" "* **api:** new flags"
new_repo "breaking footer"
commit "fix: a" "Some text.

BREAKING CHANGE: the flag
is gone

Co-Authored-By: A <a@example.com>"
prepare 1.0.0; has "$NOTES" "* the flag is gone"; lacks "$NOTES" "Co-Authored"
new_repo "breaking chore"; commit "chore!: drop Go 1.20"; prepare 1.0.0; has "$NOTES" "* drop Go 1.20"
new_repo "breaking footer on a chore"; commit "ci: x" "BREAKING CHANGE: gone"; prepare 1.0.0; has "$NOTES" "* gone"
new_repo "breaking footer with a hyphen"; commit "docs(a): x" "BREAKING-CHANGE: gone"; prepare 1.0.0; has "$NOTES" "* **a:** gone"
new_repo "reverted breaking chore"; commit "chore!: a"; revert HEAD; prepare none
new_repo "not breaking"; commit "fix: a" "this is not a breaking change: really"; prepare 0.4.1

new_repo "revert of a released commit"; revert HEAD; prepare 0.4.1
has "$NOTES" "### Reverts"; has "$NOTES" "* feat: old"
new_repo "reverted before release"; commit "feat: a"; revert HEAD; prepare none
new_repo "reverted breaking change"; commit "fix: b"; commit "feat!: a"; revert HEAD; prepare 0.4.1
has "$NOTES" "* b (["; lacks "$NOTES" "BREAKING"; lacks "$NOTES" "Reverts"
new_repo "reverted, then restored"; commit "feat: a"; revert HEAD; revert HEAD Reapply; prepare 0.5.0
has "$NOTES" "* a (["; lacks "$NOTES" "Reverts"
new_repo "restored after a released revert"; revert HEAD; git tag v0.4.1; commit 'Reapply "feat: old"' "This reverts commit $(git rev-parse HEAD)."; prepare 0.5.0
has "$NOTES" "* old (["

new_repo "commits on a merged branch"
git checkout -q -b side; commit "feat: side"; git checkout -q main; commit "docs: a"
git merge -q --no-ff -m "Merge pull request #1 from side" side
prepare 0.5.0; has "$NOTES" "* side (["

new_repo "no tag"; git tag -d v0.4.0 >/dev/null; commit "feat: a"
if scripts/release.sh prepare "$TMP/$n/out" >"$TMP/$n/log" 2>&1; then fail "prepare succeeded"; fi
has "$TMP/$n/log" "No v* tag found"

new_repo "order"; for m in "fix(b): 2" "fix(a): z" "fix: y" "fix(b): 1" "fix(a): c"; do commit "$m"; done; prepare 0.4.1
is order "$(sed -n 's/^\* \(.*\) (\[.*/\1/p' "$NOTES")" "y
**a:** c
**a:** z
**b:** 1
**b:** 2"

### Publishing, and carrying on after a failure at each step

# shellcheck disable=SC2016
SUBJECT='a "quoted" `thing` $HOME'

# A pushed repository with a release prepared and built, checked out as the workflow does.
new_build() {
  new_repo "$1"
  commit "feat: $SUBJECT"
  git push -q origin main v0.4.0
  # shellcheck disable=SC2016
  printf '#!/bin/sh\n[ "$(cat refused)" != "$1" ]\n' > "$TMP/$n/remote.git/hooks/update"
  chmod +x "$TMP/$n/remote.git/hooks/update"
  refuse nothing
  prepare 0.5.0
  DIST="$TMP/$n/dist"
  mkdir "$DIST"
  for f in ipmi-connect_0.5.0_linux_amd64.tar.gz ipmi-connect_0.5.0.cdx.json ipmi-connect-desktop_0.5.0.cdx.json; do echo "$f" > "$DIST/$f"; done
  (cd "$DIST" && sha256sum -- * > sha256sums.txt)
  BUILT=$(git rev-parse HEAD)
  api reset
  checkout
}
refuse() { echo "$1" > "$TMP/$n/remote.git/refused"; } # the ref the remote will not accept
# A new shallow checkout of the commit that was built, as each run of the publish job has.
checkout() {
  checkouts=$((checkouts + 1))
  git init -q "$TMP/$n/checkout$checkouts"
  cd "$TMP/$n/checkout$checkouts"
  git remote add origin "file://$TMP/$n/remote.git"
  git fetch -q --depth 1 origin "$BUILT"
  git checkout -q "$BUILT"
}
api() { curl -fsS -X POST "$HTTP_PROXY/_test/$1" -d "${2:-}"; }
publish() { scripts/release.sh publish "$TMP/$n/out" "$DIST" >"$TMP/$n/log" 2>&1; }
must_publish() { publish || { fail "publish failed:"; cat "$TMP/$n/log" >&2; }; }
must_fail() { if publish; then fail "publish succeeded"; fi; }
remote() { git -C "$TMP/$n/remote.git" "$@"; }
# "<published> <drafts> <v0.5.0 pushed?> <commits on main since the build>"
state() { echo "$(api state) $(remote tag -l v0.5.0 | wc -l | tr -d ' ') $(remote rev-list --count "$BUILT..main")"; }
published() {
  is state "$(state)" "1 0 1 1"
  is "the tag" "$(remote rev-parse v0.5.0)" "$(remote rev-parse main)"
  is "the files in the release commit" "$(remote diff --name-only "$BUILT" main)" CHANGELOG.md
  is "the commit subject" "$(remote show -s --format=%s main)" "chore(release): 0.5.0 [skip ci]"
  is "the commit author" "$(remote show -s --format='%an <%ae>' main)" "github-actions[bot] <41898282+github-actions[bot]@users.noreply.github.com>"
  remote show main:CHANGELOG.md > "$TMP/$n/changelog"
  has "$TMP/$n/changelog" "* $SUBJECT (["
  is "the older entry" "$(tail -n 1 "$TMP/$n/changelog")" "## [0.4.0] old entry"
  is "the release notes" "$(api notes)" "$(<"$TMP/$n/out/notes.md")"
  is "the assets" "$(api assets)" "ipmi-connect-desktop_0.5.0.cdx.json|SBOM, desktop build (CycloneDX)
ipmi-connect_0.5.0.cdx.json|SBOM (CycloneDX)
ipmi-connect_0.5.0_linux_amd64.tar.gz|
sha256sums.txt|SHA256 Checksums"
}

new_build "publish"; must_publish; published
checkout; must_publish; has "$TMP/$n/log" "already published"; published

new_build "an upload fails"; api fail upload; must_fail
is "state without drafts" "$(state | cut -d' ' -f1,3,4)" "0 0 0"
api fail ""; checkout; must_publish; published

for ref in refs/heads/main refs/tags/v0.5.0; do
  new_build "$ref is refused"; refuse "$ref"; must_fail; is state "$(state)" "0 1 0 0"
  refuse nothing; checkout; must_publish; published
done

new_build "making it public fails"; api fail publish; must_fail; is state "$(state)" "0 1 1 1"
api fail ""; checkout; must_publish; published

new_build "listing releases fails"; api fail list; must_fail; is state "$(state)" "0 0 0 0"

new_build "main moved during the build"
(cd "$TMP/$n/repo" && commit "docs: later" && git push -q origin main)
must_fail; has "$TMP/$n/log" "main has moved"; is state "$(state)" "0 0 0 1"

new_build "the tag belongs to another commit"; remote tag v0.5.0 v0.4.0
must_fail; has "$TMP/$n/log" "not a release of this commit"; is state "$(state)" "0 0 1 0"

new_build "someone else's draft"; api draft someone
must_fail; has "$TMP/$n/log" "by someone is in the way"; is state "$(state)" "0 1 0 0"

new_build "a dry run's version"; echo 0.5.0-dry-run > "$TMP/$n/out/version"
must_fail; has "$TMP/$n/log" "Bad version"; is state "$(state)" "0 0 0 0"

new_build "a changed asset"; echo x >> "$DIST/ipmi-connect_0.5.0.cdx.json"
must_fail; has "$TMP/$n/log" "do not match"; is state "$(state)" "0 0 0 0"

echo "Test repositories: $TMP"
if (( fails )); then echo "$fails check(s) failed" >&2; exit 1; fi
echo "ok: $n scenarios"
