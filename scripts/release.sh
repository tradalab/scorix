#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "usage: scripts/release.sh vX.Y.Z [--tag | --push]" >&2
  echo "  with no flag: a dry run that checks the tree and prints what would be pinned, committed and tagged." >&2
  echo "  --tag:  pins every nested module that requires scorix to vX.Y.Z, commits that, and tags vX.Y.Z" >&2
  echo "          and <module>/vX.Y.Z for each of them on that one commit." >&2
  echo "  --push: --tag, then pushes the current branch and every tag in one atomic push; the branch" >&2
  echo "          must already hold everything origin has." >&2
  exit 2
}

version="${1:-}"
mode="${2:-dry-run}"
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || usage
case "$mode" in dry-run | --tag | --push) ;; *) usage ;; esac

root="$(git rev-parse --show-toplevel)"
cd "$root"

core="github.com/tradalab/scorix"

lockstep=()
skipped=()
while IFS= read -r gomod; do
  dir="$(dirname "$gomod")"
  if go mod edit -json "$gomod" | tr -d ' \n\t' | grep -q "\"Require\":\[[^]]*{\"Path\":\"$core\",\"Version\""; then
    lockstep+=("$dir")
  else
    skipped+=("$dir")
  fi
done < <(git ls-files -- '*/go.mod' | sort)

tags=("$version")
for m in "${lockstep[@]}"; do
  tags+=("$m/$version")
done

problems=()
if [[ -n "$(git status --porcelain)" ]]; then
  problems+=("the working tree is not clean; commit or stash first")
fi
for tag in "${tags[@]}"; do
  if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
    problems+=("the tag $tag already exists")
  fi
done
branch="$(git symbolic-ref --short -q HEAD || true)"
if [[ "$mode" == "--push" ]]; then
  if [[ -z "$branch" ]]; then
    problems+=("HEAD is detached; --push needs a branch to push with the tags")
  else
    remote="$(git ls-remote origin "refs/heads/$branch" | cut -f1)"
    if [[ -n "$remote" ]] && ! git merge-base --is-ancestor "$remote" HEAD 2>/dev/null; then
      problems+=("origin/$branch has commits this branch lacks; pull first")
    fi
  fi
fi
for wf in .github/workflows/scorix-pr.yml .github/workflows/scorix-release.yml; do
  if ! grep -A6 'scorix-version:' "$wf" | grep -q "default: \"$version\""; then
    problems+=("$wf does not default scorix-version to $version; see RELEASE.md section A")
  fi
done

echo "release: $version"
for m in "${lockstep[@]}"; do
  echo "  $m: require $core $version, tag $m/$version"
done
for m in "${skipped[@]}"; do
  echo "  $m: does not require $core; not tagged here (tag it by hand when it changes)"
done

if ((${#problems[@]} > 0)); then
  for p in "${problems[@]}"; do
    echo "release: $p" >&2
  done
  exit 1
fi

if [[ "$mode" == "dry-run" ]]; then
  echo "release: dry run; nothing changed. Run again with --tag or --push."
  exit 0
fi

for m in "${lockstep[@]}"; do
  (cd "$m" && go mod edit -require="$core@$version" && go build ./...)
done
changed=()
for m in "${lockstep[@]}"; do
  if [[ -n "$(git status --porcelain "$m/go.mod")" ]]; then
    changed+=("$m/go.mod")
  fi
done
if ((${#changed[@]} > 0)); then
  git add "${changed[@]}"
  git commit -q -m "chore: require scorix $version in nested modules"
fi

for tag in "${tags[@]}"; do
  git tag -a "$tag" -m "$tag"
done
echo "release: tagged ${tags[*]} on $(git rev-parse --short HEAD)"

if [[ "$mode" == "--push" ]]; then
  git push --atomic origin "HEAD:refs/heads/$branch" "${tags[@]}"
else
  echo "release: push them with: git push --atomic origin HEAD:refs/heads/${branch:-<branch>} ${tags[*]}"
fi
