#!/usr/bin/env bash
# Licensed to the Apache Software Foundation (ASF) under one
# or more contributor license agreements.  See the NOTICE file
# distributed with this work for additional information
# regarding copyright ownership.  The ASF licenses this file
# to you under the Apache License, Version 2.0 (the
# "License"); you may not use this file except in compliance
# with the License.  You may obtain a copy of the License at
#
#   http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing,
# software distributed under the License is distributed on an
# "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
# KIND, either express or implied.  See the License for the
# specific language governing permissions and limitations
# under the License.

set -euo pipefail
# shellcheck source=testlib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/testlib.sh"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
tool_copy="${tmp}/release-tools"
cp -R "$TOOLS_ROOT" "$tool_copy"
repo="${tmp}/repo"
remote="${tmp}/remote.git"
fake_bin="${tmp}/fake-bin"
mkdir -p "$fake_bin"

git init -q "$repo"
git -C "$repo" config user.name "Release Test"
git -C "$repo" config user.email "release-test@example.com"
printf 'source\n' > "${repo}/source.txt"
copy_installation_files "$repo" operator-9.9.9
git -C "$repo" add source.txt config helm-charts
git -C "$repo" commit -q -m initial
git -C "$repo" tag 9.9.9
git init -q --bare "$remote"
git -C "$repo" push -q "$remote" refs/tags/9.9.9

cat > "${tool_copy}/release.env" <<EOF
ROOT="${tool_copy}"
REPO_DIR="${repo}"
VERSION="9.9.9"
TAG="\${VERSION}"
GIT_REMOTE="${remote}"
PKG_BASE="apache-doris-operator-\${VERSION}-src"
ARCHIVE_PREFIX="\${PKG_BASE}/"
DEV_SVN_BASE="https://dist.example.test/dev/doris/doris-operator"
DEV_SVN_DIR="\${DEV_SVN_BASE}/\${VERSION}"
RELEASE_SVN_BASE="https://dist.example.test/release/doris/doris-operator"
RELEASE_SVN_DIR="\${RELEASE_SVN_BASE}/\${VERSION}"
KEYS_URL="https://downloads.example.test/doris/KEYS"
DEV_KEYS_SVN_BASE="https://dist.example.test/dev/doris"
RELEASE_KEYS_SVN_BASE="https://dist.example.test/release/doris"
APACHE_ID="release-manager"
APACHE_EMAIL="release-manager@apache.org"
SIGNER_NAME="Release Manager"
SIGNING_KEY="0123456789ABCDEF0123456789ABCDEF01234567"
GITHUB_REPO="apache-test/doris-operator"
GITHUB_TAG_URL="https://github.example.test/apache/doris-operator/releases/tag/\${TAG}"
RELEASE_NOTES_URL="https://github.example.test/apache/doris-operator/issues/512"
VERIFY_GUIDE_URL="https://doris.example.test/release-verify"
DOWNLOAD_PAGE_URL="https://github.example.test/apache/doris-operator/releases/tag/\${TAG}"
DOCKER_IMAGE="apache/doris:operator-\${VERSION}"
DOCKER_IMAGE_URL="https://hub.example.test/r/apache/doris/tags?name=operator-\${VERSION}"
HELM_REPO_URL="https://doris.example.test/charts"
BINARY_DIR="${tmp}/binaries"
VOTE_TO="dev@example.test"
ANNOUNCE_TO="announce@example.test"
WORK_DIR="${tmp}/work"
EOF

export FAKE_GPG_LOG="${tmp}/gpg.log"
export FAKE_SVN_LOG="${tmp}/svn.log"
export FAKE_GH_LOG="${tmp}/gh.log"
export FAKE_GH_RELEASE="${tmp}/gh-release-is-draft"
: > "$FAKE_GPG_LOG"
: > "$FAKE_SVN_LOG"
: > "$FAKE_GH_LOG"
rm -f "$FAKE_GH_RELEASE"

cat > "${fake_bin}/gpg" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE_GPG_LOG"
if [[ " $* " == *" --with-colons "* ]]; then
  printf 'sec:-:4096:1:TESTKEY:0:0:::::::scESC:::+:::23:\n'
  printf 'fpr:::::::::0123456789ABCDEF0123456789ABCDEF01234567:\n'
  exit 0
fi
if [[ " $* " == *" --list-secret-keys "* ]]; then
  exit 0
fi
output=""
while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --output) output="$2"; shift 2 ;;
    --verify) [[ -f "$2" && -f "$3" ]]; exit 0 ;;
    *) shift ;;
  esac
done
[[ -n "$output" ]] || exit 1
printf 'fake signature\n' > "$output"
EOF
chmod +x "${fake_bin}/gpg"

cat > "${fake_bin}/svn" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE_SVN_LOG"
command="$1"
shift
case "$command" in
  info)
    url="${@: -1}"
    [[ -n "${FAKE_EXISTING_URL:-}" && "$url" == "$FAKE_EXISTING_URL" ]]
    ;;
  checkout)
    destination="${@: -1}"
    mkdir -p "$destination"
    ;;
  ls)
    [[ -n "${FAKE_SVN_LS_FILE:-}" && -f "${FAKE_SVN_LS_FILE:-}" ]] || exit 1
    cat "$FAKE_SVN_LS_FILE"
    ;;
  add|status|commit) exit 0 ;;
  *) exit 1 ;;
esac
EOF
chmod +x "${fake_bin}/svn"

cat > "${fake_bin}/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE_GH_LOG"
[[ "${1:-}" != "auth" ]] || exit 0
[[ -z "${FAKE_GH_ERROR:-}" ]] || { echo "$FAKE_GH_ERROR" >&2; exit 1; }
case "${1:-} ${2:-}" in
  'release view')
    [[ -f "$FAKE_GH_RELEASE" ]] || { echo 'release not found' >&2; exit 1; }
    cat "$FAKE_GH_RELEASE"
    ;;
  'release create') printf 'false\n' > "$FAKE_GH_RELEASE" ;;
  *) exit 1 ;;
esac
EOF
chmod +x "${fake_bin}/gh"

test_path="${fake_bin}:${PATH}"
unset FAKE_EXISTING_URL || true
if ! printf 'y\ny\n' | PATH="$test_path" "${tool_copy}/02-package-sign-upload.sh" > "${tmp}/dev-output" 2>&1; then
  cat "${tmp}/dev-output" >&2
  fail "candidate workflow failed"
fi

source_archive="${tmp}/work/apache-doris-operator-9.9.9-src.tar.gz"
assert_exists "$source_archive"
assert_exists "${source_archive}.asc"
assert_exists "${source_archive}.sha512"
assert_file_contains "$FAKE_SVN_LOG" "https://dist.example.test/dev/doris/doris-operator/9.9.9"
staged_dev="${tmp}/work/dev-svn/9.9.9"
assert_exists "${staged_dev}/apache-doris-operator-9.9.9-src.tar.gz"
assert_exists "${staged_dev}/apache-doris-operator-9.9.9-src.tar.gz.asc"
assert_exists "${staged_dev}/apache-doris-operator-9.9.9-src.tar.gz.sha512"
staged_dev_count="$(find "$staged_dev" -maxdepth 1 -type f | wc -l | tr -d ' ')"
assert_eq "3" "$staged_dev_count"

complete="${tool_copy}/07-release-complete.sh"
binaries="${tmp}/binaries"
package_binaries() {
  local name
  mkdir -p "$binaries"
  printf 'index\n' > "${binaries}/index.yaml"
  for name in doris-9.9.9.tgz dorisctl-9.9.9-linux-amd64.tar.gz; do
    printf '%s\n' "$name" > "${binaries}/${name}"
    (cd "$binaries" && sha512sum "$name" > "${name}.sha512")
    printf 'fake signature\n' > "${binaries}/${name}.asc"
  done
}
# Runs step 07 where it must stop, and checks the reason and that no page appeared.
assert_no_page() {
  local reason="$1" answer="${2:-y}"
  if printf '%s\n' "$answer" | PATH="$test_path" "$complete" 9.9.9 --push > "${tmp}/no-page" 2>&1; then
    fail "published the release page although: ${reason}"
  fi
  assert_file_contains "${tmp}/no-page" "$reason"
  assert_file_not_contains "$FAKE_GH_LOG" "release create"
  assert_not_exists "$FAKE_GH_RELEASE"
}

# The page must not appear before the vote ended and the source was published.
package_binaries
assert_no_page "cannot find the source release at https://dist.example.test/release/doris/doris-operator/9.9.9/"
rm -r "$binaries"

: > "$FAKE_SVN_LOG"
: > "$FAKE_GPG_LOG"
if ! printf 'y\ny\n' | PATH="$test_path" "${tool_copy}/04-publish-source.sh" > "${tmp}/release-output" 2>&1; then
  cat "${tmp}/release-output" >&2
  fail "formal source release failed"
fi
assert_file_contains "$FAKE_SVN_LOG" "https://dist.example.test/release/doris/doris-operator/9.9.9"
assert_file_not_contains "$FAKE_SVN_LOG" "https://dist.example.test/dev/doris/doris-operator"
assert_file_contains "$FAKE_GPG_LOG" "apache-doris-operator-9.9.9-src.tar.gz"
staged_release="${tmp}/work/release-svn/9.9.9"
staged_release_count="$(find "$staged_release" -maxdepth 1 -type f | wc -l | tr -d ' ')"
assert_eq "3" "$staged_release_count"

# A repeated run of a finished source release must not repackage or upload again.
: > "$FAKE_SVN_LOG"
: > "$FAKE_GPG_LOG"
release_listing="${tmp}/release-listing"
printf '%s\n' \
  'apache-doris-operator-9.9.9-src.tar.gz' \
  'apache-doris-operator-9.9.9-src.tar.gz.asc' \
  'apache-doris-operator-9.9.9-src.tar.gz.sha512' > "$release_listing"
export FAKE_SVN_LS_FILE="$release_listing"
export FAKE_EXISTING_URL="https://dist.example.test/release/doris/doris-operator/9.9.9"
if ! printf 'y\ny\n' | PATH="$test_path" "${tool_copy}/04-publish-source.sh" > "${tmp}/rerun-output" 2>&1; then
  cat "${tmp}/rerun-output" >&2
  fail "repeated source release run was not idempotent"
fi
assert_file_contains "${tmp}/rerun-output" "release files already published"
assert_file_not_contains "$FAKE_SVN_LOG" "checkout"
assert_file_not_contains "$FAKE_SVN_LOG" "commit"
[[ ! -s "$FAKE_GPG_LOG" ]] || fail "repeated source release run signed the artifacts again"

# The page needs every file of step 06, intact and signed.
assert_no_page "06-package-binaries.sh"
package_binaries
printf 'changed\n' >> "${binaries}/doris-9.9.9.tgz"
assert_no_page "does not match its checksum"
package_binaries
rm "${binaries}/dorisctl-9.9.9-linux-amd64.tar.gz.asc"
assert_no_page "has no valid signature"
package_binaries
assert_no_page "stopped before creating" n
FAKE_GH_ERROR='error connecting to api.github.com' assert_no_page "error connecting to api.github.com"

: > "$FAKE_GH_LOG"
if ! printf 'y\n' | PATH="$test_path" "$complete" 9.9.9 --push > "${tmp}/page-output" 2>&1; then
  cat "${tmp}/page-output" >&2
  fail "publishing the release page failed"
fi
notes_file="${tmp}/work/github-release-notes.md"
assert_file_contains "$notes_file" "https://github.example.test/apache/doris-operator/issues/512"
assert_file_contains "$notes_file" "docker pull apache/doris:operator-9.9.9"
assert_file_contains "$notes_file" "https://hub.example.test/r/apache/doris/tags?name=operator-9.9.9"
assert_file_contains "$notes_file" "https://dist.example.test/release/doris/doris-operator/9.9.9/apache-doris-operator-9.9.9-src.tar.gz"
assert_file_contains "$notes_file" "helm repo add doris https://doris.example.test/charts"
created="$(grep -F "release create 9.9.9 --repo apache-test/doris-operator --verify-tag" "$FAKE_GH_LOG")"
for name in doris-9.9.9.tgz dorisctl-9.9.9-linux-amd64.tar.gz; do
  for suffix in '' .asc .sha512; do
    [[ " $created " == *" ${binaries}/${name}${suffix} "* ]] || fail "did not attach ${name}${suffix}"
  done
done
[[ "$created" != *index.yaml* ]] || fail "attached the index, which belongs on the website"
assert_exists "${tmp}/work/announce-email.txt"
assert_exists "${tmp}/work/announce-email.eml"

# A published page stays as it is, and a draft is not a published page.
: > "$FAKE_GH_LOG"
if ! printf 'y\n' | PATH="$test_path" "$complete" 9.9.9 --push > "${tmp}/page-rerun" 2>&1; then
  cat "${tmp}/page-rerun" >&2
  fail "repeated release page run was not idempotent"
fi
assert_file_contains "${tmp}/page-rerun" "is already published: https://github.example.test/apache/doris-operator/releases/tag/9.9.9"
printf 'true\n' > "$FAKE_GH_RELEASE"
if printf 'y\n' | PATH="$test_path" "$complete" 9.9.9 --push > "${tmp}/page-draft" 2>&1; then
  fail "took a draft for the published release page"
fi
assert_file_contains "${tmp}/page-draft" "is a draft"
if grep -E 'release (create|edit|delete|upload)' "$FAKE_GH_LOG"; then fail "changed an existing release page"; fi

: > "$FAKE_SVN_LOG"
printf '%s\n' 'apache-doris-operator-9.9.9-src.tar.gz' > "$release_listing"
if printf 'y\ny\n' | PATH="$test_path" "${tool_copy}/04-publish-source.sh" > "${tmp}/partial-output" 2>&1; then
  fail "formal source release accepted an incomplete release directory"
fi
assert_file_contains "${tmp}/partial-output" "incomplete release directory"
assert_file_not_contains "$FAKE_SVN_LOG" "checkout"
assert_file_not_contains "$FAKE_SVN_LOG" "commit"
unset FAKE_SVN_LS_FILE

: > "$FAKE_SVN_LOG"
export FAKE_EXISTING_URL="https://dist.example.test/dev/doris/doris-operator/9.9.9"
if printf 'y\ny\n' | PATH="$test_path" "${tool_copy}/02-package-sign-upload.sh" >/dev/null 2>&1; then
  fail "candidate workflow overwrote an existing SVN version directory"
fi
assert_file_not_contains "$FAKE_SVN_LOG" "checkout"
assert_file_not_contains "$FAKE_SVN_LOG" "commit"

# Every installation file must already name the released image in the tag.
unset FAKE_EXISTING_URL
: > "$FAKE_SVN_LOG"
for file in config/operator/{operator,disaggregated-operator,operator-sign-ns}.yaml helm-charts/doris-operator/values.yaml; do
  copy_installation_files "$repo" operator-9.9.9
  sed "s/operator-9.9.9$/operator-9.9.8/" "${repo}/${file}" > "${tmp}/stale"
  cp "${tmp}/stale" "${repo}/${file}"
  git -C "$repo" commit -qam "stale ${file}"
  git -C "$repo" tag -f 9.9.9 >/dev/null
  git -C "$repo" push -qf "$remote" refs/tags/9.9.9
  if printf 'y\ny\n' | PATH="$test_path" "${tool_copy}/02-package-sign-upload.sh" > "${tmp}/stale-output" 2>&1; then
    fail "candidate workflow accepted an older image in ${file}"
  fi
  assert_file_contains "${tmp}/stale-output" "${file} in tag 9.9.9 must use apache/doris:operator-9.9.9"
done
[[ ! -s "$FAKE_SVN_LOG" ]] || fail "candidate workflow used SVN before checking the installation files"

pass
