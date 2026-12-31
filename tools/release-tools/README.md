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
Steps 01–04 handle source archives, signatures and checksums, SVN and the vote
email. After the vote, step 05 pushes the container images, step 06 packages the
Helm charts and `dorisctl`, and step 07 publishes the GitHub release with these
files. The last step puts the Helm index on the website.
PR Checks still run on pull requests and pushes to master.

## Prerequisites

For source releases install `git`, `gpg`, `svn`, `svnmucc`, `sha512sum`, `curl`, `gzip`, and `gh`.
The selected Git tag must already exist locally and on the remote configured by
`GIT_REMOTE`. `gh` must be authenticated for `GITHUB_REPO` (`gh auth login`, or
export `GH_TOKEN`). Only step 07 uses it.

The default remote is `https://github.com/apache/doris-operator.git`.
Use `DORIS_RELEASE_REMOTE` to specify a local name for that upstream if needed.
Steps 01–04 read the configured version or the `DORIS_RELEASE_TAG` override.
Steps 05–07 always take an explicit tag as the first argument. They compare the
local and upstream tag commits, and build from a temporary export of that commit.
The checked-out branch and any uncommitted changes stay out of the build.
Use a final numeric tag such as `27.0.0`.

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

### 4. Publish the source after the vote

```bash
./04-publish-source.sh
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
confirmations. If the release SVN already holds all three files, there is nothing
left to do. A directory with only some of them is reported as incomplete and needs
manual repair.

### 5. Publish the Operator and debug images

Use a Docker Buildx builder configured for Linux amd64 and arm64. Log in to
Docker Hub with an account authorized to push to `apache/doris`. Use the preview
to verify the source commit.

```bash
# Set TAG to the approved release tag in your shell.
./05-publish-images.sh "$TAG"                # Preview only
./05-publish-images.sh "$TAG" --push         # Confirm and publish
```

The script publishes only `apache/doris:operator-<tag>` and `apache/doris:debug-<tag>`.
**Never move `operator-latest`.** It stays on 26.0.1. The manifests and charts up to
26.0.1 use it and pull it on every start, so a newer Operator there would run with
their old CRDs and permissions.

The builds run one after the other. An image that is already published stays as it is, so
run the script again if the second build fails. If it cannot tell whether an image exists,
it stops. Check each manifest with `docker buildx imagetools inspect` and record its digest.
Describe the images as convenience builds and link to the approved source
in the release notes and Docker Hub description.

### 6. Package the Helm charts and dorisctl

Install Helm, Go, Git, tar and sha512sum. The script uploads nothing, so you can also
run it before the vote.

```bash
# The website serves this index at https://doris.apache.org/charts/index.yaml.
INDEX=/path/to/doris-website/static/charts/index.yaml

# Choose ONE command. Only use --initial if the website has no index yet.
./06-package-binaries.sh "$TAG" --initial --sign
./06-package-binaries.sh "$TAG" --merge "$INDEX" --sign
```

The files are in `bin/release/<tag>/` under the Operator checkout, each with a SHA-512
checksum and a detached `.asc` signature. Helm's own provenance files use a different
format. Omit `--sign` only for a rehearsal, because step 07 needs the signatures. The
script does not overwrite the directory. To package again, remove it first.

- The charts `doris`, `doris-operator`, `doris-disaggregated` and `doris-foundationdb`.
  Each wrapper chart uses the release version. Database and bundled dependency versions
  remain unchanged. The packaged Operator defaults to `apache/doris:operator-<tag>`.
- `dorisctl` for Linux and macOS on amd64 and arm64.
- `index.yaml` for the website. It points to the charts on the page of the GitHub release.
  Use the latest website index for updates. The historical `index.yaml` at the root of the
  Operator repository is stale. Do not merge it or a third-party repository wholesale.

Review the package contents, licenses and bundled third-party dependencies. Include any
official release packages in the applicable vote, signing and
[ASF distribution process](https://infra.apache.org/release-distribution).

### 7. Publish the GitHub release

```bash
./07-release-complete.sh "$TAG"              # Preview only
./07-release-complete.sh "$TAG" --push       # Confirm and publish
```

The preview needs no network access. It writes `github-release-notes.md`,
`announce-email.txt` and `announce-email.eml` under `WORK_DIR` and prints them. The notes
link the release-note issue (`RELEASE_NOTES_URL`), the operator image (`DOCKER_IMAGE`, for
example `apache/doris:operator-27.0.0`), the Helm repository and the formal source artifacts.

`--push` turns the existing Git tag into a GitHub release on `GITHUB_REPO`, with the charts,
`dorisctl`, their checksums and signatures attached. It stops if

- the three source files are not in release SVN, which means that the vote or step 04 is
  not finished
- step 06 has not run, or one of its files is changed or not signed.

`gh release create` runs with `--verify-tag`, so it publishes the existing tag and never
creates one. The page becomes public after all files are uploaded. The script never changes a
page that is already published. Edit it on GitHub, or add a file with `gh release upload`.

### 8. Publish the Helm index

1. Submit `bin/release/<tag>/index.yaml` to the website as `static/charts/index.yaml`. Review
   the difference from the current file first. If another release landed in the meantime,
   merge its index with the **same** archives in the root of the Operator checkout:

   ```bash
   helm repo index "bin/release/$TAG" --merge "$INDEX" \
     --url "https://github.com/apache/doris-operator/releases/download/$TAG"
   ```

2. When the website serves the new index, install from it with a clean client. Test a previous
   version too. If this fails, restore the previous website index.

   ```bash
   helm repo add doris https://doris.apache.org/charts --force-update
   helm pull doris/doris-operator --version "$TAG"
   ```

3. Send the announcement.

## Safety boundaries

- No script creates, updates, or pushes a Git tag; the GitHub release is
  published from the existing tag with `gh release create --verify-tag`.
- No script replaces an image, an attached file or the notes of a published release.
- Local and remote tags are compared by peeled commit ID.
- Generated signatures and checksums are verified immediately.
- Dev and release uploads stop before checkout if the version directory exists.
- SVN target URLs and staged files are shown before both confirmations.
- SVN uploads contain only the source archive, signature, and checksum.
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
