.PHONY: install lint lint-check test test-postgres demo standalone build clean tf-fmt tf-check format-ui format-ui-check lint-ui

install:
	uv sync --dev --extra lint --locked

TY_PATHS := ./src ./ui ./tests ./extension ./tools/test_*.py ./tools/ci ./plugins

# The Python files published to adk-recipes, whose CI type-checks them with
# mypy. `uvx` runs mypy outside the project environment, as that CI does, so
# third-party imports resolve as missing and are ignored in both places.
MYPY_PATHS := $(shell git ls-files --cached --others --exclude-standard -- \
	'src/*.py' 'plugins/*.py' 'extension/*.py' 'tests/*.py' 'tools/*.py' 'ui/*.py' \
	'skills/ask-aqa-agent/*.py')
MYPY := uvx mypy --ignore-missing-imports --follow-imports=silent \
	--disable-error-code=annotation-unchecked

lint:
	uv sync --dev --extra lint --locked
	uv run --locked python tools/ci/check_conventions.py --fix
	uv run --locked ruff check . --fix
	uv run --locked ruff format .
	uv run --locked ty check $(TY_PATHS)
	@echo "$(MYPY) <$(words $(MYPY_PATHS)) exported files>"
	@$(MYPY) $(MYPY_PATHS)

lint-check:
	uv sync --dev --extra lint --locked
	uv run --locked python tools/ci/check_conventions.py
	uv run --locked ruff check .
	uv run --locked ruff format . --check
	uv run --locked ty check $(TY_PATHS)
	@echo "$(MYPY) <$(words $(MYPY_PATHS)) exported files>"
	@$(MYPY) $(MYPY_PATHS)

# Formats (Biome) and lints (ESLint + Biome) the dashboard frontend; the
# scripts in ui/web/package.json define the versions and file coverage.
format-ui:
	npm --prefix ui/web run format

format-ui-check:
	npm --prefix ui/web run format:check

lint-ui:
	npm --prefix ui/web run lint

# Discovers tests using `testpaths` configured in pyproject.toml.
test:
	uv run --locked pytest

# Runs Cloud SQL tests against a temporary Docker PostgreSQL container.
# Starts the container, waits for it to accept connections, runs the
# @pytest.mark.postgres tests, and stops the container when done.
PG_CONTAINER := aqa-test-postgres
PG_PORT := 15432
test-postgres:
	@docker rm -f $(PG_CONTAINER) 2>/dev/null || true
	docker run -d --name $(PG_CONTAINER) \
		-e POSTGRES_USER=aqa -e POSTGRES_PASSWORD=aqa -e POSTGRES_DB=aqa \
		-p 127.0.0.1:$(PG_PORT):5432 postgres:17-alpine
	@echo "Waiting for PostgreSQL to accept connections..."
	@for i in $$(seq 1 30); do \
		docker exec $(PG_CONTAINER) pg_isready -U aqa -q 2>/dev/null && break; \
		sleep 1; \
	done
	AQA_DATABASE_URL="postgresql+pg8000://aqa:aqa@localhost:$(PG_PORT)/aqa" \
		uv run --locked pytest -m postgres -v; \
	status=$$?; \
	docker rm -f $(PG_CONTAINER) >/dev/null; \
	exit $$status

# The whole dashboard against a generated month of data: no GCP project, no
# deployment, no model. See tools/mock_ui.sh for the scenario knobs, including
# the two that generate a deployment with nothing to report.
#
# The build is not optional here: ui/static_v2 is gitignored and nothing but
# the image's Node stage produces it, so without it `app.py` has no front end
# to serve and says so instead.
demo: ui/web/node_modules
	npm --prefix ui/web run build
	tools/mock_ui.sh

# Runs AQuA locally against a deployed agent without deploying AQuA infrastructure.
# Uses live models and in-process storage rather than mock data.
#
# Requires Application Default Credentials (ADC). Loads configuration from
# shell variables and `src/ambient_quality_agent/.env` (see standalone in `.env.example`).
# Validates configuration first to fail immediately before npm build steps.
standalone:
	@AQA_STANDALONE=1 uv run --locked python tools/check_config.py
	@if [ -f tools_internal/security/check_security.py ]; then python3 tools_internal/security/check_security.py --respect-skip-env; fi
	@$(MAKE) --no-print-directory ui/web/node_modules
	@echo "Building the dashboard; a minute or so on a cold cache."
	npm --prefix ui/web run build
	AQA_STANDALONE=1 AQA_SECURITY_CHECKED=1 tools/local_ui.sh

# `npm ci` deletes node_modules and reinstalls it, which is ~30s, so make it
# conditional on the lockfile having actually moved. The touch is what makes
# that comparison work: `npm ci` leaves the directory's mtime *behind* the
# lockfile's, so without it every single run reinstalls.
ui/web/node_modules: ui/web/package-lock.json
	npm --prefix ui/web ci
	@touch ui/web/node_modules

build:
	uv build

clean:
	rm -rf dist/ build/ *.egg-info site/

tf-fmt:
	terraform fmt -recursive terraform

# The local run of what the terraform-check workflow does. `-backend=false`
# keeps it credential-free: validate needs the provider schema, not state.
tf-check:
	terraform fmt -check -recursive terraform
	@for dir in terraform/bootstrap terraform/modules/aqa terraform/examples/single-project; do \
		echo "==> $$dir"; \
		terraform -chdir=$$dir init -backend=false -input=false >/dev/null || exit 1; \
		terraform -chdir=$$dir validate || exit 1; \
	done

# Optional local additions; skipped when the file does not exist.
-include tools_internal/internal.mk
