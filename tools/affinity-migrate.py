#!/usr/bin/env python3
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

"""Check all DorisClusters before upgrading. Optionally write private migration plans."""

import argparse
import copy
import json
import os
from pathlib import Path
import subprocess
import sys


RESOURCE = "dorisclusters.doris.selectdb.com"
OPTIONS = (
    ("beSpec", "enableFeAffinity", "fe", 15),
    ("brokerSpec", "kickOffAffinityBe", "be", 20),
)
PREFERRED = "preferredDuringSchedulingIgnoredDuringExecution"


def preference(cluster, target, weight):
    return {
        "weight": weight,
        "podAffinityTerm": {
            "topologyKey": "kubernetes.io/hostname",
            "labelSelector": {"matchLabels": {
                "app.doris.ownerreference/name": f"{cluster}-{target}",
                "app.kubernetes.io/component": target,
            }},
        },
    }


def plan(cluster):
    """One atomic JSON patch per CR. Neither patch replaces unrelated settings."""
    meta = cluster["metadata"]
    identity = {"op": "test", "path": "/metadata/uid", "value": meta["uid"]}
    forward = [identity, {"op": "test", "path": "/metadata/generation", "value": meta["generation"]}]
    rollback = [identity]
    actions = []
    spec = cluster.get("spec")
    if spec is None:
        return actions, forward, rollback
    if not isinstance(spec, dict):
        raise ValueError("spec")
    for component, key, target, weight in OPTIONS:
        current = spec.get(component)
        if current is None:
            continue
        if not isinstance(current, dict):
            raise ValueError(f"spec.{component}")
        if key not in current:
            continue
        path = f"/spec/{component}"
        migrated = copy.deepcopy(current)
        enabled = migrated.pop(key)
        if type(enabled) is not bool:
            raise ValueError(f"spec.{component}.{key}")
        forward.append({"op": "remove", "path": f"{path}/{key}"})
        if enabled:
            affinity = migrated.setdefault("affinity", {})
            if not isinstance(affinity, dict) or not isinstance(affinity.setdefault("podAffinity", {}), dict):
                raise ValueError(f"{path}/affinity/podAffinity")
            terms = affinity["podAffinity"].setdefault(PREFERRED, [])
            if not isinstance(terms, list):
                raise ValueError(f"{path}/affinity/podAffinity/{PREFERRED}")
            term = preference(meta["name"], target, weight)
            if term not in terms:
                terms.append(term)
                forward.append({"op": "add", "path": path + "/affinity", "value": affinity})
        # Restore only against the exact converted component after reverting
        # the CRD. Stop rather than overwrite any subsequent user edits.
        rollback.append({"op": "test", "path": path, "value": migrated})
        rollback.append({"op": "replace", "path": path, "value": current})
        action = "convert to podAffinity (may roll Pods)" if enabled else "remove false"
        actions.append(f"{component}.{key} {action}")
    return actions, forward, rollback


def save(path, obj):
    with os.fdopen(os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as stream:
        json.dump(obj, stream, indent=2)
        stream.write("\n")


def check(directory):
    # Do not infer a successful migration from an empty list after pruning.
    raw = subprocess.check_output(["kubectl", "get", "crd", RESOURCE, "--ignore-not-found", "-o", "json"])
    if not raw.strip():
        print("No DorisCluster CRD installed.")
        return 0
    versions = json.loads(raw)["spec"]["versions"]
    schema = next(v["schema"]["openAPIV3Schema"] for v in versions if v["name"] == "v1" and v["served"])
    fields = schema["properties"]["spec"]["properties"]
    if not any(key in fields.get(component, {}).get("properties", {}) for component, key, _, _ in OPTIONS):
        print("This CRD has no legacy affinity fields. It cannot verify earlier values. Check source manifests and backups.")
        return 1 if directory else 0

    clusters = json.loads(subprocess.check_output(["kubectl", "get", RESOURCE, "-A", "-o", "json"]))
    affected = 0
    for cluster in clusters["items"]:
        meta = cluster["metadata"]
        try:
            actions, forward, rollback = plan(cluster)
        except ValueError as field:
            sys.exit(f'{meta["namespace"]}/{meta["name"]} invalid {field}. Stop and check the source manifest.')
        if not actions:
            continue
        print(f'{meta["namespace"]}/{meta["name"]}  ' + ", ".join(actions))
        affected += 1
        if directory:
            if affected == 1:
                directory.mkdir(mode=0o700)
            folder = directory / meta["namespace"] / meta["name"]
            folder.mkdir(parents=True, mode=0o700)
            save(folder / "original.json", cluster)
            save(folder / "migrate.json", forward)
            save(folder / "rollback.json", rollback)

    if affected and not directory:
        print("Stop before changing the CRD or Operator. Run tools/affinity-migrate.py --plan NEW_DIRECTORY "
              "and follow doc/operation/affinity.md.", file=sys.stderr)
        return 1
    if affected:
        print(f"Saved {affected} private plan(s) in {directory}. Review before applying. No cluster changes made.")
    else:
        print("No legacy affinity fields found in live DorisClusters.")
    return 0


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--plan", type=Path, metavar="NEW_DIRECTORY",
                        help="save affected CRs, migration patches and rollback patches without writing to Kubernetes")
    try:
        sys.exit(check(parser.parse_args().plan))
    except (OSError, subprocess.CalledProcessError, ValueError, KeyError, TypeError, AttributeError, StopIteration) as err:
        # API responses may include inline credentials. Never echo them.
        sys.exit(f"Affinity check failed ({type(err).__name__}). Do not upgrade or use a partial plan. "
                 "Check the Kubernetes context, read permissions, CRD and output path.")
