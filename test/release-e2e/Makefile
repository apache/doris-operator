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

# Runs the release tests. Settings come from config/release.env, see config/release.env.example.
SHELL := /bin/bash
TIMEOUT ?= 3h
REPORTS ?= reports
NAME ?= $(subst /,-,$(or $(FOCUS),$(LABEL),all))
# Two runs at the same time need different names. They must not both install or upgrade the Operator.
RUN = set -a; [ ! -f config/release.env ] || . config/release.env; set +a; export RUN=$(NAME); mkdir -p $(REPORTS); \
	go test -v -tags=release_e2e -count=1 -timeout $(TIMEOUT) ./suites/ -ginkgo.v -ginkgo.no-color -ginkgo.junit-report=$(abspath $(REPORTS))/$(NAME).xml

.PHONY: unit
unit: ## Check the code of the tests without a cluster.
	go vet -tags=release_e2e ./...
	go test -tags=release_e2e -count=1 ./framework/

.PHONY: fast-smoke
fast-smoke: ## Install the Operator, run a cluster, add a node and delete it.
	$(MAKE) run LABEL=fast-smoke

.PHONY: run
run: ## Run the tests of LABEL, such as dcr, or those that match FOCUS, such as S3-09.
	$(RUN) $(if $(LABEL),-ginkgo.label-filter='$(LABEL)') $(if $(FOCUS),-ginkgo.focus='$(FOCUS)')

.PHONY: list
list: ## List the tests without running them.
	go test -tags=release_e2e -count=1 ./suites/ -ginkgo.dry-run -ginkgo.v | grep -oE '(SMOKE|S[0-9]-[0-9]+) .*' | sort -u
