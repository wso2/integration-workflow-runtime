#!/usr/bin/env bash
# Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
#
# Choreo Labs licenses this file to you under the Apache License,
# Version 2.0 (the "License"); you may not use this file except
# in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing,
# software distributed under the License is distributed on an
# "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
# KIND, either express or implied.  See the License for the
# specific language governing permissions and limitations
# under the License.

# Cuts a release: `make release RELEASE_VERSION=v0.1.0 [REMOTE=wso2]` tags the current commit and pushes the tag, which
# starts .github/workflows/release.yml. Without RELEASE_VERSION, the next version from resolve_next_version.sh is used.

set -euo pipefail

version="${1:-}"
remote="${2:-origin}"

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

if [[ -n "$(git status --porcelain)" ]]; then
    echo "refusing to release from a dirty worktree" >&2
    exit 1
fi
branch="$(git symbolic-ref --quiet --short HEAD || true)"
if [[ -z "$branch" ]]; then
    echo "refusing to release from a detached HEAD" >&2
    exit 1
fi
if [[ "$branch" != main && ! "$branch" =~ ^release-[0-9]+\.[0-9]+\.x$ ]]; then
    echo "refusing to release from branch $branch; use main or a release-X.Y.x branch" >&2
    exit 1
fi
if [[ -z "$version" ]]; then
    version="v$(.github/scripts/resolve_next_version.sh "$branch")"
fi
if [[ ! "$version" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]]; then
    echo "usage: $0 vMAJOR.MINOR.PATCH[-PRERELEASE] [remote]" >&2
    exit 1
fi
if git rev-parse --quiet --verify "refs/tags/$version" >/dev/null; then
    echo "tag $version already exists" >&2
    exit 1
fi

remote_status=0
git ls-remote --exit-code --refs "$remote" "refs/tags/$version" >/dev/null 2>&1 || remote_status=$?
if [[ "$remote_status" -eq 0 ]]; then
    echo "tag $version already exists on $remote" >&2
    exit 1
elif [[ "$remote_status" -ne 2 ]]; then
    echo "unable to check tag $version on $remote" >&2
    exit 1
fi

git tag -a "$version" -m "Release $version"
if ! git push "$remote" "refs/tags/$version"; then
    git tag -d "$version" >/dev/null
    echo "push to $remote failed; removed the local tag $version so the release can be retried" >&2
    exit 1
fi
echo "Pushed $version to $remote; the Release workflow builds and publishes it."
