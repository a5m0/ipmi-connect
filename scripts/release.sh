#!/usr/bin/env bash
# Picks the next version, writes its release notes and publishes it. Used by the release workflow.
#
#   release.sh prepare <dir>              write <dir>/version and <dir>/notes.md; publishes nothing
#   release.sh prepare <dir> --dry-run    the same, but if no release is due use a test version,
#                                         such as 0.5.1-dry-run, which publish refuses
#   release.sh publish <dir> <assets>     publish that version with the files in <assets>
#
# prepare needs git-cliff (.github/release/requirements.txt). publish needs gh, GH_TOKEN and
# GITHUB_REPOSITORY.
#
# publish can be run again after a failure, on the same commit: nothing is public until its last
# step, and it carries on from whatever the earlier run finished.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BRANCH=main
BOT="github-actions[bot]"

die() { echo "${GITHUB_ACTIONS:+::error::}$*" >&2; exit 1; }

# Commits since tag $1 that cancel out: a commit and its revert, neither yet released. Newest
# first, so that reverting a revert brings the original commit back.
cancelled() {
  local range hash target
  local -A gone=()
  range=$(git rev-list "$1..HEAD")
  while read -r hash; do
    if [[ -z "$hash" || -n "${gone[$hash]:-}" ]]; then continue; fi
    target=$(git show -s --format=%B "$hash" | sed -n 's/^This reverts commit \([0-9a-f]\{40\}\).*/\1/p' | head -n 1)
    if [[ -n "$target" ]] && grep -qx "$target" <<<"$range"; then
      gone[$hash]=1 gone[$target]=1
    fi
  done < <(git rev-list --topo-order "$1..HEAD")
  if (( ${#gone[@]} )); then printf '%s\n' "${!gone[@]}"; fi
}

prepare() {
  local out=$1 dry_run=${2:-} last next hash
  last=$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null) ||
    die "No v* tag found. Tag the last release first; without one the version would start again."
  local cliff=(git-cliff --config "$ROOT/.github/release/cliff.toml" --offline)
  for hash in $(cancelled "$last"); do cliff+=(--skip-commit "$hash"); done

  next=$("${cliff[@]}" --bumped-version)
  # With nothing to release git-cliff repeats the last version and succeeds.
  if [[ "$next" == "$last" || -z "$next" ]]; then
    if [[ -n "$dry_run" && "$last" =~ ^(v[0-9]+\.[0-9]+\.)([0-9]+)$ ]]; then
      next="${BASH_REMATCH[1]}$((BASH_REMATCH[2] + 1))-dry-run"
      mkdir -p "$out"
      echo "No release is due since $last. This dry run builds the test version ${next#v}, which cannot be published." | tee "$out/notes.md"
      echo "${next#v}" > "$out/version"
      return
    fi
    die "No release is due: no feat, fix, perf, revert or breaking commits since $last."
  fi
  [[ "$next" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "git-cliff gave an unexpected version: $next"
  if git rev-parse -q --verify "refs/tags/$next" >/dev/null; then die "Tag $next already exists."; fi

  mkdir -p "$out"
  "${cliff[@]}" --unreleased --tag "$next" --output "$out/notes.md"
  grep -q '^\* ' "$out/notes.md" || die "The release notes for $next are empty."
  echo "${next#v}" > "$out/version"
  echo "Last release $last, next release $next"
}

# "<id> <draft> <author>" of each release for tag $1. Drafts are included.
releases() {
  gh api --paginate "repos/$GITHUB_REPOSITORY/releases?per_page=100" \
    --jq ".[] | select(.tag_name == \"$1\") | \"\(.id) \(.draft) \(.author.login)\""
}

publish() {
  local dir=$1 assets=$2 version tag head remote found id draft author pushed=
  version=$(<"$dir/version")
  [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "Bad version: $version"
  tag="v$version"
  head=$(git rev-parse HEAD)
  (cd "$assets" && sha256sum --check --strict --quiet sha256sums.txt) || die "The assets do not match sha256sums.txt."
  compgen -G "$assets/*_${version}_*" >/dev/null || die "The assets were not built for $version."

  # Where did an earlier run get to?
  remote=$(git ls-remote origin "refs/tags/$tag" | cut -f1)
  if [[ -n "$remote" ]]; then
    git fetch -q --no-tags origin "refs/tags/$tag"
    [[ "$(git rev-parse 'FETCH_HEAD^')" == "$head" ]] || die "Tag $tag already exists, and is not a release of this commit."
    pushed=1
  elif [[ "$(git ls-remote origin "refs/heads/$BRANCH" | cut -f1)" != "$head" ]]; then
    die "$BRANCH has moved since this build started. Nothing was published; start a new release."
  fi
  found=$(releases "$tag")
  while read -r id draft author; do
    if [[ -z "$id" ]]; then continue; fi
    if [[ "$draft" == false ]]; then
      [[ -n "$pushed" ]] || die "Release $tag exists without its tag."
      echo "$tag is already published."
      return
    fi
    [[ "$author" == "$BOT" ]] || die "A draft release for $tag by $author is in the way. Delete it or publish it first."
    echo "Deleting the unfinished draft of $tag"
    gh api -X DELETE "repos/$GITHUB_REPOSITORY/releases/$id"
  done <<<"$found"

  # 1. A draft with every asset. Only maintainers can see it.
  local files=() f
  for f in "$assets"/*; do
    case "$(basename "$f")" in
      ipmi-connect_*.cdx.json) f+="#SBOM (CycloneDX)" ;;
      ipmi-connect-desktop_*.cdx.json) f+="#SBOM, desktop build (CycloneDX)" ;;
      sha256sums.txt) f+="#SHA256 Checksums" ;;
    esac
    files+=("$f")
  done
  gh release create "$tag" --repo "$GITHUB_REPOSITORY" --draft --title "$tag" --notes-file "$dir/notes.md" "${files[@]}"
  id=$(releases "$tag" | cut -d' ' -f1)
  [[ "$id" =~ ^[0-9]+$ ]] || die "Expected one draft of $tag, found: ${id:-none}"

  # 2. The changelog commit and the tag, both or neither. Not forced, so it fails if main moved.
  if [[ -z "$pushed" ]]; then
    { cat "$dir/notes.md"; echo; cat CHANGELOG.md; } > "$dir/CHANGELOG.md"
    cp "$dir/CHANGELOG.md" CHANGELOG.md
    git add CHANGELOG.md
    { echo "chore(release): $version [skip ci]"; echo; cat "$dir/notes.md"; } |
      git -c user.name="$BOT" -c user.email="41898282+$BOT@users.noreply.github.com" commit -q --cleanup=verbatim -F -
    git tag "$tag"
    # gh supplies the token, so it is never written to the git configuration.
    git -c credential.helper= -c credential.helper='!gh auth git-credential' \
      push -q --atomic origin "HEAD:refs/heads/$BRANCH" "refs/tags/$tag"
  fi

  # 3. Make it public.
  gh api -X PATCH "repos/$GITHUB_REPOSITORY/releases/$id" -F draft=false -f make_latest=true --jq '"Published " + .html_url'
}

case "${1:-}:$#:${3:-}" in
  prepare:2:) prepare "$2" ;;
  prepare:3:--dry-run) prepare "$2" "$3" ;;
  publish:3:*) publish "$2" "$3" ;;
  *) sed -n '2,14s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" >&2; exit 2 ;;
esac
