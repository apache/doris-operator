<!--
Licensed to the Apache Software Foundation (ASF) under one
or more contributor license agreements.  See the NOTICE file
distributed with this work for additional information
regarding copyright ownership.  The ASF licenses this file
to you under the Apache License, Version 2.0 (the
"License"); you may not use this file except in compliance
with the License.  You may obtain a copy of the License at

  http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing,
software distributed under the License is distributed on an
"AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
KIND, either express or implied.  See the License for the
specific language governing permissions and limitations
under the License.
-->

# Doris Operator release tools

All publishing steps are manual. Pushing a tag starts no release jobs.
Steps 01–04 handle source archives, source signatures and checksums, SVN,
GitHub releases and email drafts. Step 05 builds and pushes container images
on request. Step 06 prepares local Helm packages and the website index.
PR Checks still run on pull requests and pushes to master.

## Prerequisites

For source releases install `git`, `gpg`, `svn`, `svnmucc`, `sha512sum`, `curl`, `gzip`, and `gh`.
The selected Git tag must already exist locally and on the remote configured by
`GIT_REMOTE`. `gh` must be authenticated for `GITHUB_REPO` (`gh auth login`, or
export `GH_TOKEN`). Only step 04 uses it.

The default remote is `https://github.com/apache/doris-operator.git`.
Use `DORIS_RELEASE_REMOTE` to specify a local name for that upstream if needed.
Steps 01–04 read the configured version or the `DORIS_RELEASE_TAG` override.
Steps 05 and 06 always take an explicit tag as the first argument. They compare
the local and upstream tag commits and use a temporary export of that commit.
The checked-out branch and any uncommitted changes stay out of the build.
Use a final numeric tag such as `26.0.1`. Older tags retain their original
Dockerfiles and chart metadata.

Set the version in these files **before you create the tag**. Users install from
the tag, and an older image may not know the arguments in the manifests.

- `config/operator/operator.yaml`, `config/operator/disaggregated-operator.yaml`
  and `config/operator/operator-sign-ns.yaml`: the Operator image.
- `helm-charts/doris-operator/values.yaml`: `dorisOperator.image.tag`.
- `README.md` at the root: the version in the installation steps.

Steps 02 and 05 stop if a manifest or the chart in the tag names another image.
After the release, set the manifests and the chart on `master` to the next
version, so that they never combine new arguments with a published image.

Edit `release.env` before each release. In particular, verify:

- `VERSION`, `TAG`, `GIT_REMOTE`, and all derived artifact/SVN paths.
- `APACHE_ID`, `APACHE_EMAIL`, and `SIGNER_NAME`.
- `SIGNING_KEY`: required full fingerprint of a locally available secret key.
- release notes, verification, download, and mailing-list URLs.
- `GITHUB_REPO`, plus `DOCKER_IMAGE` and `DOCKER_IMAGE_URL` for the operator
  image published with this release, for example `apache/doris:operator-26.0.1`.
- `WORK_DIR`, which stores generated artifacts, SVN working copies, and drafts.

`TAG` must be the final version with no RC suffix. Source artifacts and SVN
version directories also use the final version:

```text
apache-doris-operator-26.0.0-src.tar.gz
apache-doris-operator-26.0.0-src.tar.gz.asc
apache-doris-operator-26.0.0-src.tar.gz.sha512
```

SVN credentials are never stored in `release.env` or generated mail files.
Export them in the shell that runs a publishing script:

```bash
export ASF_USERNAME="<apache-id>"
export ASF_PASSWORD="<apache-ldap-password>"
```

Find the full signing-key fingerprint with:

```bash
gpg --list-secret-keys --keyid-format=long --with-fingerprint
```

Copy that fingerprint into `release.env`; `01-check-env.sh` exits immediately
with this guidance when `SIGNING_KEY` is empty.

## Workflow

Run commands from this directory:

```bash
cd tools/release-tools
```

### 1. Check the signing environment

```bash
./01-check-env.sh
```

This requires the signing-key fingerprint configured in `release.env`, checks
the required tools, configures `GPG_TTY`, checks the recommended SHA-512 GPG
preferences, verifies the shared Doris `KEYS` file, and performs a local
sign/verify test. Editing `gpg.conf` and appending a public key to the dev and
release `KEYS` files each require explicit confirmation.

### 2. Package a release candidate when needed

```bash
./02-package-sign-upload.sh
```

This verifies that the local and remote tags resolve to the same commit,
creates a deterministic source archive with `git archive` and `gzip -n`, signs
it, writes a SHA-512 sidecar, and uploads the three source files to:

```text
https://dist.apache.org/repos/dist/dev/doris/doris-operator/<version>/
```

If the configured dev SVN directory already exists, skip this step or select a
new version. The script refuses to overwrite an existing version directory and
asks for confirmation both before staging and before commit.

### 3. Generate the vote email

```bash
./03-vote-mail.sh
```

This writes `vote-email.txt` and `vote-email.eml` under `WORK_DIR`.
It prints the subject and body, then leaves sending to the release manager.

Both vote and announcement drafts start with a `Subject:` line followed by a
blank line, so the mail title never has to be retyped.

### 4. Complete a passed release

```bash
./04-release-complete.sh
```

The formal release is created independently from dev SVN. The script re-checks
the local and remote tag, freshly packages the selected Git tag, signs the new
archive, creates a fresh checksum, and uploads those newly generated source
files to:

```text
https://dist.apache.org/repos/dist/release/doris/doris-operator/<version>/
```

It does not inspect, compare, promote, move, or delete anything under dev SVN.
It refuses to overwrite an existing release directory and requires two
confirmations.

Once the release files are in release SVN, the script turns the existing Git
tag into a GitHub release on `GITHUB_REPO`. The notes are written to
`github-release-notes.md` under `WORK_DIR`, printed for review, and published
with `gh` after one more confirmation. They link the release-note issue
(`RELEASE_NOTES_URL`), the operator image (`DOCKER_IMAGE`, for example
`apache/doris:operator-26.0.1`, with its `docker pull` command and
`DOCKER_IMAGE_URL`), and the formal source artifacts. `gh release create` runs
with `--verify-tag`, so it publishes the existing tag and never creates one.

Finally the script writes `announce-email.txt` and `announce-email.eml`.

The whole run is idempotent, so an interrupted release can simply be repeated:

- release files already present in release SVN are detected by name, and
  packaging, signing, and the SVN commit are skipped;
- a release directory holding only some of the three files is reported as
  incomplete and stops the run for manual repair;
- an existing GitHub release whose notes already match is left untouched, and
  differing notes are replaced only after an explicit confirmation.

To publish or refresh only the GitHub release:

```bash
./04-release-complete.sh --github-only
```

To regenerate only the announcement drafts:

```bash
./04-release-complete.sh --mail-only
```

`--github-only` skips packaging, GPG, checksums, SVN, and the mail drafts.
`--mail-only` skips Git, packaging, GPG, checksums, SVN, and GitHub.

### 5. Publish the Operator and debug images

Use a Docker Buildx builder configured for Linux amd64 and arm64. Log in to
Docker Hub with an account authorized to push to `apache/doris`. Confirm who
owns each tag and check for an existing image before pushing. A second push
can overwrite a published tag. Use the preview to verify the source commit.

```bash
# Set TAG to the approved release tag in your shell.
./05-publish-images.sh "$TAG"                # Preview only
./05-publish-images.sh "$TAG" --push         # Confirm and publish
```

The script publishes only `apache/doris:operator-<tag>` and `apache/doris:debug-<tag>`.
**Never move `operator-latest`.** It stays on 26.0.1. The manifests and charts up to
26.0.1 use it and pull it on every start, so a newer Operator there would run with
their old CRDs and permissions. The script runs the builds sequentially.
If the second build fails, inspect the registry before retrying. Check each
manifest with `docker buildx imagetools inspect` and record its digest.
Describe the images as convenience builds and link to the approved source
in the release notes and Docker Hub description.

### 6. Prepare local Helm packages and the website index

Install Helm, Git, tar and sha512sum. Supply the public HTTPS directory in
which the release manager plans to put the archives. Use stable, anonymous
download URLs without credentials or expiring query strings. The website
URL that users pass to `helm repo add` can be on a different host.

```bash
# Set TAG, the public package directory and a current website checkout.
BASE="https://downloads.example.org/doris-operator/$TAG"
WEBSITE=/path/to/doris-website
INDEX="$WEBSITE/static/charts/index.yaml"

# Choose ONE command. Only use --initial when creating a new repository.
./06-package-charts.sh "$TAG" --url "$BASE" --initial --sign
./06-package-charts.sh "$TAG" --url "$BASE" --merge "$INDEX" --sign
```

The example domain and website path are placeholders. Use the latest approved
website index for updates. The historical `index.yaml` at the root of the
Operator repository is stale. Do not merge it or a third-party repository
wholesale. Merging preserves older URLs, so keep old archives reachable or
verify their digests and update the URLs separately when moving storage.

Output defaults to `bin/release/<tag>/helm/` under the Operator checkout.
Use `--output-dir DIR` to select a new directory. The script refuses to
overwrite existing output. It lints, packages and renders `doris`,
`doris-operator`, `doris-disaggregated` and `doris-foundationdb`. Each wrapper
chart uses the release version. Database and bundled dependency versions
remain unchanged. The packaged Operator defaults to `apache/doris:operator-<tag>`.
The checked-in development values are left intact.

Each package has a SHA-512 sidecar. Use `--sign` with the configured GPG
fingerprint to produce and verify detached `.asc` files. Omit it for a local
rehearsal. Helm's own provenance files use a different format. Keep the exact
reviewed archives and matching index together, since repackaging can change
timestamps and digests.

1. Review the package contents, licenses and bundled third-party dependencies.
   Include any official release packages in the applicable vote, signing and
   [ASF distribution process](https://infra.apache.org/release-distribution).
   The source SVN scripts only upload the source archive and its sidecars.
2. After approval, upload the archives and sidecars manually to the chosen
   host. Check all four URLs against the local checksums from a clean client.
   A successful HTTP status alone can conceal an HTML error page.
3. Review the index diff against the current website branch. If another release
   landed, merge the latest index with the **same** archives using
   `helm repo index "$OUTPUT" --url "$BASE" --merge "$INDEX"`.
   Submit only the reviewed index to the website, for example at
   `static/charts/index.yaml`. Neither script writes to the website checkout.
4. Once deployed, run `helm repo add doris "$DORIS_HELM_REPO"`,
   `helm repo update doris`, and `helm pull doris/doris-operator --version "$TAG"`.
   Test a previous version too. If validation fails, restore the previous website
   index and retain all files referenced by it.

## Safety boundaries

- No script creates, updates, or pushes a Git tag; the GitHub release is
  published from the existing tag with `gh release create --verify-tag`.
- Local and remote tags are compared by peeled commit ID.
- Generated signatures and checksums are verified immediately.
- Dev and release uploads stop before checkout if the version directory exists.
- SVN target URLs and staged files are shown before both confirmations.
- SVN uploads contain only the source archive, signature, and checksum.
- Existing GitHub release notes are replaced only after a confirmation.
- Public emails are drafts only.
- No email was sent by any script; the release manager sends drafts manually.
- Formal release packaging is independent from dev SVN.

## Tests

The suite requires Helm. It uses temporary Git repositories, real Helm packaging
and fake Docker, GPG, GitHub and SVN commands. It does not publish artifacts,
modify a real keyring or send messages.

```bash
./tests/run.sh
```
