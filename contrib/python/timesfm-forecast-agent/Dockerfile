# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# The agent has no login of its own. On Cloud Run, deploy it private
# (--no-allow-unauthenticated), as deployment/deploy.sh does, so only callers
# with roles/run.invoker get through.
#
# This one image is the whole recipe: the agent, with TimesFM running in its
# own process on CPU. TimesFM is set up as its README describes
# (https://github.com/google-research/timesfm#from-pypi): timesfm[torch] from
# PyPI with CPU-only PyTorch. The build downloads the TimesFM weights from
# Hugging Face and keeps them in the image, so a running container never
# calls Hugging Face, and the loaded model serves every forecast.
#
# LICENSE: by default only the TimesFM 2.5 weights
# (google/timesfm-2.5-200m-pytorch, Apache-2.0) are baked. The TimesFM 3.0
# weights (google/timesfm-3.0-pytorch) are under
# timesfm-non-commercial-license-v1.0: non-commercial, non-production use
# only. They are baked only when VERSIONS includes 3.0, and the image then
# carries that restriction:
#   docker build --build-arg VERSIONS="2.5 3.0" ...

FROM python:3.11-slim

# 0.9.8 or later: pyproject.toml uses [tool.uv] exclude-dependencies.
RUN pip install --no-cache-dir uv==0.11.14

# Non-root user that owns the code and the virtual environment.
RUN useradd --create-home --uid 1000 appuser

WORKDIR /code

# Copy only dependency metadata first so edits under app/ reuse the cached
# dependency, PyTorch and weight layers below.
COPY --chown=appuser:appuser ./pyproject.toml ./README.md ./uv.lock* ./

# Readable by any user, so the container can also run as the host user (to
# read a mounted credentials file); writable only by appuser. Done before the
# sync, because changing the virtual environment's owner or modes afterwards
# would store a second copy of it in a new layer.
RUN chown appuser:appuser /code && chmod -R a+rX /code

USER appuser

# uv and the libraries keep their caches in the user's home. Set here so it
# does not depend on how a platform resolves that home.
ENV HOME=/home/appuser

# Bytecode is compiled at build time, so a new container does not spend its
# start, and its first forecast, compiling the packages again.
ENV UV_COMPILE_BYTECODE=1 \
    HF_HUB_DISABLE_TELEMETRY=1

# uv.lock holds every dependency except PyTorch. PyPI's Linux wheels of torch
# are the CUDA build, so the CPU-only build comes from the PyTorch CPU index
# (see [tool.uv] in pyproject.toml).
RUN UV_NO_CACHE=1 uv sync --frozen --no-dev --no-install-project
RUN UV_NO_CACHE=1 uv pip install --torch-backend cpu torch==2.15.0

# The TimesFM versions the agent may load (TIMESFM_VERSIONS), and where their
# weights are kept: under /code, so any user can read them.
ARG VERSIONS="2.5"
ENV TIMESFM_VERSIONS="${VERSIONS}" \
    HF_HOME=/code/hf

# Bake the weights without importing app/ (the repos are not gated; no token).
# Each version is downloaded and loaded, so the build fails if it cannot load.
# Downloading the 3.0 weights means accepting timesfm-non-commercial-license-v1.0.
RUN set -f; \
    first=""; \
    for v in $(printf '%s' "${VERSIONS}" | tr ',' ' '); do \
      [ -n "$first" ] || first="$v"; \
      case "$v" in \
        2.5) UV_NO_CACHE=1 uv run --no-sync python -c \
               "import timesfm; timesfm.TimesFM_2p5_200M_torch.from_pretrained('google/timesfm-2.5-200m-pytorch', torch_compile=False)" || exit 1 ;; \
        3.0) UV_NO_CACHE=1 uv run --no-sync python -c \
               "import timesfm; timesfm.TimesFM3Forecaster.from_pretrained('google/timesfm-3.0-pytorch', device='cpu')" || exit 1 ;; \
        *) echo "TimesFM version must be 2.5 or 3.0 (got '$v')." >&2; exit 1 ;; \
      esac; \
    done; \
    [ -n "$first" ] || { echo "VERSIONS must not be empty" >&2; exit 1; }

# The image works offline from here on.
ENV HF_HUB_OFFLINE=1

COPY --chown=appuser:appuser ./app ./app
# The documented values: .dockerignore excludes .env, so .env.example becomes
# the image's .env (app/__init__.py loads it; real values come from the
# platform's environment, which takes precedence).
COPY --chown=appuser:appuser ./.env.example ./.env
# Install the local package editable with --no-deps (matches `uv sync`, avoids
# a second copy of app/ that misses /code/.env when imported outside /code, and
# avoids a second `uv sync` that would remove torch).
RUN chmod -R a+rX /code/app && chmod a+r /code/.env \
    && set -f \
    && first="" \
    && for v in $(printf '%s' "${VERSIONS}" | tr ',' ' '); do first="$v"; break; done \
    && sed -i "s/^TIMESFM_DEFAULT_VERSION=.*/TIMESFM_DEFAULT_VERSION=${first}/" /code/.env \
    && UV_NO_CACHE=1 uv pip install --no-deps -e .

ARG AGENT_VERSION=0.1.0
ENV AGENT_VERSION=${AGENT_VERSION}

EXPOSE 8080

# --no-sync: start from the environment built above without checking it
# against uv.lock again, so a start needs no network and no write access to
# the environment (torch is in it, but not in uv.lock).
CMD ["uv", "run", "--no-sync", "uvicorn", "app.fast_api_app:app", "--host", "0.0.0.0", "--port", "8080"]
