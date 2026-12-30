# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

SHELL := /bin/bash
export PROJECT_ID ?= $(GOOGLE_CLOUD_PROJECT)
export REGION ?= us-central1

# Boolean config flags to toggle skill surfacing personas across both retail skills
export SURFACE_GEMINI_SKILL ?= true
export SURFACE_AGENTS_SKILL ?= true

surface: surface-product-search surface-virtual-tryon

surface-product-search:
	@$(MAKE) -C skills/product-search surface

surface-virtual-tryon:
	@$(MAKE) -C skills/virtual-tryon surface

# Install only for Rovo CLI, without changing the shared agent directories.
install-rovo-skills: skills/product-search/SKILL.md skills/virtual-tryon/SKILL.md
	@set -e; \
	dest="$${HOME:?HOME is required}/.rovo/skills"; \
	mkdir -p "$$dest"; \
	for skill in product-search virtual-tryon; do \
		target="$$dest/retail-$$skill"; \
		if [[ -e "$$target" || -L "$$target" ]]; then \
			echo "Skipping existing $$target"; \
			continue; \
		fi; \
		ln -s "$$PWD/skills/$$skill" "$$target"; \
		echo "Linked $$target"; \
	done

setup-product-search:
	@$(MAKE) -C skills/product-search setup

setup-virtual-tryon:
	@$(MAKE) -C skills/virtual-tryon setup

test-rovo-skills:
	bash test-rovo-skills.sh

test: test-rovo-skills
	cd skills/product-search && uv run pytest
	cd skills/virtual-tryon && uv run pytest

.PHONY: install-rovo-skills test-rovo-skills surface surface-product-search surface-virtual-tryon setup-product-search setup-virtual-tryon test
