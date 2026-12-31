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
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/release-common.sh
source "${HERE}/lib/release-common.sh"

usage() {
  cat <<USAGE
Usage: $0 TAG [--push]
Write the notes of the GitHub release and the announcement mail, and print them.
--push publishes the GitHub release with the files of step 06 after a confirmation.
USAGE
}
if [[ "${1:-}" == --help ]]; then usage; exit 0; fi
[[ -n "${1:-}" ]] || { usage >&2; exit 1; }
DORIS_RELEASE_TAG="$1"
shift
source "${HERE}/release.env"
push=0
for arg in "$@"; do
  case "$arg" in
    --push) push=1 ;;
    *) die "unknown argument: $arg" ;;
  esac
done

write_announce_email() {
  local subject body_file eml_file body
  mkdir -p "$WORK_DIR"
  subject="[ANNOUNCE] Apache Doris Operator ${VERSION} release"
  body_file="${WORK_DIR}/announce-email.txt"
  eml_file="${WORK_DIR}/announce-email.eml"

  body="$(
    cat <<EOF
Hi all,

We are pleased to announce the release of Apache Doris Operator ${VERSION}.

Apache Doris Operator automates the deployment and management of Apache Doris clusters on Kubernetes.

Release downloads:
${DOWNLOAD_PAGE_URL}

Formal source artifact:
${RELEASE_SVN_DIR}/${PKG_BASE}.tar.gz

Release notes:
${RELEASE_NOTES_URL}

Thank you to everyone who contributed to this release.

Best regards,
${SIGNER_NAME}
EOF
  )"

  {
    printf 'Subject: %s\n' "$subject"
    printf '\n%s\n' "$body"
  } > "$body_file"
  {
    printf 'To: %s\n' "$ANNOUNCE_TO"
    printf 'Subject: %s\n' "$subject"
    printf 'Content-Type: text/plain; charset=UTF-8\n'
    printf '\n%s\n' "$body"
  } > "$eml_file"

  ok "announcement draft: ${body_file}"
  ok "mail draft: ${eml_file}"
  printf 'Subject: %s\n' "$subject"
  printf '%s\n' '----------------------------------------------------------------'
  printf '%s\n' "$body"
  printf '%s\n' '----------------------------------------------------------------'
  printf 'Review and send the message manually to %s. No email was sent.\n' "$ANNOUNCE_TO"
}

# Writes the GitHub release notes and prints only the file path.
write_github_release_notes() {
  local notes_file="${WORK_DIR}/github-release-notes.md"
  mkdir -p "$WORK_DIR"

  cat > "$notes_file" <<EOF
Apache Doris Operator ${VERSION} is released.

## Release note

${RELEASE_NOTES_URL}

## Docker image

\`${DOCKER_IMAGE}\`

\`\`\`shell
docker pull ${DOCKER_IMAGE}
\`\`\`

${DOCKER_IMAGE_URL}

## Source download

The official Apache source release of ${VERSION}:

- ${RELEASE_SVN_DIR}/${PKG_BASE}.tar.gz
- ${RELEASE_SVN_DIR}/${PKG_BASE}.tar.gz.asc
- ${RELEASE_SVN_DIR}/${PKG_BASE}.tar.gz.sha512

## Helm charts and dorisctl

The files attached to this page are convenience builds from this source. The charts are
also available from the Helm repository:

\`\`\`shell
helm repo add doris ${HELM_REPO_URL} --force-update
\`\`\`

\`dorisctl preflight\` checks a cluster before you deploy it or upgrade the Operator.

## Verification

KEYS: ${KEYS_URL}

How to verify: ${VERIFY_GUIDE_URL}
EOF

  printf '%s\n' "$notes_file"
}

# Prints "false" for a published GitHub release, "true" for a draft, and
# nothing if there is none.
github_release_draft_state() {
  local output
  if output="$(gh release view "$TAG" --repo "$GITHUB_REPO" --json isDraft --jq .isDraft 2>&1)"; then
    printf '%s\n' "$output"
  elif [[ "$output" != *"release not found"* ]]; then
    die "cannot look up GitHub release ${TAG}: ${output}"
  fi
}

validate_release_config
notes_file="$(write_github_release_notes)"
ok "GitHub release notes: ${notes_file}"
printf '%s\n' '----------------------------------------------------------------'
cat "$notes_file"
printf '%s\n' '----------------------------------------------------------------'
write_announce_email

files=()
for archive in "$BINARY_DIR"/*.tgz "$BINARY_DIR"/*.tar.gz; do
  [[ -f "$archive" ]] || continue
  files+=("$archive" "$archive.asc" "$archive.sha512")
done
if [[ "$push" == 0 ]]; then
  printf 'Files to attach from %s: %s\n' "$BINARY_DIR" "${#files[@]}"
  ok "preview only, nothing was published"
  exit 0
fi

require_tools git gh gpg svn sha512sum || die "install the missing release prerequisites"
verify_tag_consistency
[[ "$(source_release_state)" == complete ]] ||
  die "cannot find the source release at ${RELEASE_SVN_DIR}/. Run ./04-publish-source.sh after the vote"
[[ "${#files[@]}" -gt 0 ]] || die "no files to attach, run ./06-package-binaries.sh"
for archive in "$BINARY_DIR"/*.tgz "$BINARY_DIR"/*.tar.gz; do
  (cd "$BINARY_DIR" && sha512sum --check "${archive##*/}.sha512") || die "${archive} does not match its checksum"
  gpg --verify "$archive.asc" "$archive" || die "${archive} has no valid signature, run step 06 with --sign"
done
gh auth status >/dev/null 2>&1 || die "gh is not authenticated; run 'gh auth login' or export GH_TOKEN"

draft="$(github_release_draft_state)"
case "$draft" in
  false)
    ok "GitHub release ${TAG} is already published: ${GITHUB_TAG_URL}"
    exit 0
    ;;
  true) die "GitHub release ${TAG} is a draft. Publish or delete it on GitHub" ;;
esac
printf 'Files to attach:\n'
printf '  %s\n' "${files[@]##*/}"
confirm "Create the GitHub release for tag ${TAG} in ${GITHUB_REPO}?" ||
  die "stopped before creating the GitHub release"
# gh publishes the page only after all files are uploaded.
gh release create "$TAG" --repo "$GITHUB_REPO" --verify-tag \
  --title "Apache Doris Operator ${VERSION}" --notes-file "$notes_file" "${files[@]}"
ok "created GitHub release: ${GITHUB_TAG_URL}"
