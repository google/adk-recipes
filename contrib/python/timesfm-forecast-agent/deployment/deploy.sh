#!/usr/bin/env bash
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

# Deploys the recipe to Cloud Run as one private service: the agent, with
# TimesFM running in its own process on CPU.
#
# What it does (safe to re-run after a code change):
#   1. enables the APIs; creates an Artifact Registry repository, the bucket
#      and the agent's service account (tfa-agent)
#   2. grants the service account only what it uses: BigQuery jobs, Gemini,
#      telemetry and objects in the bucket
#   3. builds the image from the root Dockerfile with Cloud Build (skipped
#      for an image given in TFA_AGENT_IMAGE)
#   4. deploys the agent with --no-allow-unauthenticated: Cloud Run then
#      refuses every request that does not carry a Google ID token from a
#      principal with roles/run.invoker on the service, before the request
#      reaches the container
#   5. grants roles/run.invoker on the agent to TFA_INVOKERS (additive:
#      previously granted invokers are retained until removed)
#   6. stops with an error if the service lets allUsers or
#      allAuthenticatedUsers in, or answers an anonymous request
#   7. prints the values for .env and how to open the agent
#
# Usage (from the recipe folder, with gcloud signed in):
#   deployment/deploy.sh           deploy or update
#   deployment/deploy.sh delete    delete the service, its service account,
#                                  its role bindings and the images (the
#                                  bucket is kept)
#
# Settings (environment variables):
#   GOOGLE_CLOUD_PROJECT   project to deploy to (default: gcloud's project)
#   TFA_REGION             Cloud Run region (default: us-central1)
#   TFA_BUCKET             bucket for snapshots, runs and saved setups
#                          (default: <project>-timesfm-agent)
#   TFA_INVOKERS           comma-separated IAM members allowed to call the
#                          agent, e.g. user:ana@your-domain.invalid,group:team@your-domain.invalid
#                          (default: the account running this script)
#   TFA_GEMINI_ENTERPRISE  true = also let Gemini Enterprise call the agent
#                          over A2A (its Discovery Engine service agent)
#   TFA_AGENT_IMAGE        prebuilt agent image (skips the Cloud Build)

set -euo pipefail

RECIPE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROJECT="${GOOGLE_CLOUD_PROJECT:-$(gcloud config get-value project 2>/dev/null)}"
REGION="${TFA_REGION:-us-central1}"
BUCKET="${TFA_BUCKET:-${PROJECT}-timesfm-agent}"
BUCKET="${BUCKET#gs://}"
AGENT_SERVICE=tfa-agent
REPO=tfa
AGENT_PROJECT_ROLES=(
  roles/bigquery.jobUser
  roles/aiplatform.user
  roles/logging.logWriter
  roles/telemetry.tracesWriter
  roles/telemetry.metricsWriter
)

die() {
  echo "ERROR: $*" >&2
  exit 1
}

step() { echo; echo "== $*"; }

# New service accounts take a few seconds to become usable in IAM policies.
retry() {
  local n=0
  until "$@"; do
    n=$((n + 1))
    [ "$n" -ge 6 ] && return 1
    sleep $((n * 5))
  done
}

[ -n "$PROJECT" ] || die "set GOOGLE_CLOUD_PROJECT or run: gcloud config set project <id>"
[[ "$PROJECT" =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]$ ]] ||
  die "invalid GOOGLE_CLOUD_PROJECT '$PROJECT'"
[[ "$REGION" =~ ^[a-z]+-[a-z]+[0-9]+$ ]] ||
  die "invalid TFA_REGION '$REGION'"
[[ "$BUCKET" =~ ^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$ && "$BUCKET" != *..* ]] ||
  die "invalid TFA_BUCKET '$BUCKET'"
AGENT_SA="tfa-agent@${PROJECT}.iam.gserviceaccount.com"
# The agent's object access is a project-level binding limited to this bucket
# by an IAM condition, so the deploying account needs no bucket-level IAM
# rights (only resourcemanager.projects.setIamPolicy).
BUCKET_CONDITION="expression=resource.name == \"projects/_/buckets/${BUCKET}\" || resource.name.startsWith(\"projects/_/buckets/${BUCKET}/\"),title=tfa-bucket-only"
ACCOUNT="$(gcloud config get-value account 2>/dev/null)"
[ -n "$ACCOUNT" ] || die "gcloud is not signed in; run: gcloud auth login"
PROJECT_NUMBER="$(gcloud projects describe "$PROJECT" --format='value(projectNumber)')"
G=(--project "$PROJECT")
R=(--project "$PROJECT" --region "$REGION")

delete_all() {
  step "Deleting the recipe's Cloud Run service, service account and images in $PROJECT"
  gcloud run services delete "$AGENT_SERVICE" "${R[@]}" --quiet || true
  for role in "${AGENT_PROJECT_ROLES[@]}"; do
    gcloud projects remove-iam-policy-binding "$PROJECT" \
      --member "serviceAccount:${AGENT_SA}" --role "$role" \
      --condition=None --quiet >/dev/null 2>&1 || true
  done
  gcloud projects remove-iam-policy-binding "$PROJECT" \
    --member "serviceAccount:${AGENT_SA}" --role roles/storage.objectAdmin \
    --all --quiet >/dev/null 2>&1 || true
  gcloud iam service-accounts delete "$AGENT_SA" "${G[@]}" --quiet || true
  gcloud artifacts repositories delete "$REPO" --location "$REGION" \
    "${G[@]}" --quiet || true
  echo
  echo "Kept gs://${BUCKET}, which may hold saved setups. To delete it too:"
  echo "  gcloud storage rm -r gs://${BUCKET}"
}

if [ "${1:-}" = delete ]; then
  delete_all
  exit 0
fi
[ -z "${1:-}" ] || die "unknown argument '$1' (use no argument, or 'delete')"

# Who may call the agent. Refuse anything that would make it public.
if [[ "$ACCOUNT" == *.gserviceaccount.com ]]; then
  DEFAULT_INVOKER="serviceAccount:${ACCOUNT}"
else
  DEFAULT_INVOKER="user:${ACCOUNT}"
fi
IFS=',' read -r -a INVOKERS <<<"${TFA_INVOKERS:-$DEFAULT_INVOKER}"
if [ "${TFA_GEMINI_ENTERPRISE:-false}" = true ]; then
  INVOKERS+=("serviceAccount:service-${PROJECT_NUMBER}@gcp-sa-discoveryengine.iam.gserviceaccount.com")
fi
for m in "${INVOKERS[@]}"; do
  case "$m" in
    allUsers | allAuthenticatedUsers) die "TFA_INVOKERS must not contain $m: the agent stays private" ;;
    user:* | group:* | serviceAccount:* | domain:*) ;;
    *) die "TFA_INVOKERS entry '$m' needs a prefix: user:, group:, serviceAccount: or domain:" ;;
  esac
done

step "Project $PROJECT ($PROJECT_NUMBER), region $REGION, as $ACCOUNT"

step "APIs"
APIS=(
  run.googleapis.com
  cloudbuild.googleapis.com
  artifactregistry.googleapis.com
  iam.googleapis.com
  iamcredentials.googleapis.com
  bigquery.googleapis.com
  storage.googleapis.com
  aiplatform.googleapis.com
  telemetry.googleapis.com
)
if [ "${TFA_GEMINI_ENTERPRISE:-false}" = true ]; then
  APIS+=(discoveryengine.googleapis.com)
fi
gcloud services enable "${APIS[@]}" "${G[@]}"

ensure_repo() {
  gcloud artifacts repositories describe "$REPO" --location "$REGION" "${G[@]}" \
    >/dev/null 2>&1 ||
    gcloud artifacts repositories create "$REPO" --repository-format docker \
      --location "$REGION" --description "timesfm-forecast-agent images" "${G[@]}"
}

ensure_bucket() {
  gcloud storage buckets describe "gs://${BUCKET}" "${G[@]}" \
    >/dev/null 2>&1 ||
    gcloud storage buckets create "gs://${BUCKET}" "${G[@]}" --location "$REGION" \
      --uniform-bucket-level-access --public-access-prevention
}

ensure_sa() {
  gcloud iam service-accounts describe "$AGENT_SA" "${G[@]}" \
    >/dev/null 2>&1 ||
    gcloud iam service-accounts create tfa-agent \
      --display-name "timesfm-forecast-agent agent" "${G[@]}"
}

step "Artifact Registry repository, bucket and service account"
retry ensure_repo
retry ensure_bucket
retry ensure_sa

step "Roles for $AGENT_SA"
for role in "${AGENT_PROJECT_ROLES[@]}"; do
  retry gcloud projects add-iam-policy-binding "$PROJECT" \
    --member "serviceAccount:${AGENT_SA}" --role "$role" \
    --condition=None --quiet >/dev/null
done
retry gcloud projects add-iam-policy-binding "$PROJECT" \
  --member "serviceAccount:${AGENT_SA}" --role roles/storage.objectAdmin \
  --condition "$BUCKET_CONDITION" --quiet >/dev/null

TAG="$(date -u +%Y%m%d-%H%M%S)"
AR="${REGION}-docker.pkg.dev/${PROJECT}/${REPO}"
AGENT_IMAGE="${TFA_AGENT_IMAGE:-${AR}/agent:${TAG}}"

step "Image"
if [ -z "${TFA_AGENT_IMAGE:-}" ]; then
  # The root Dockerfile: the agent with timesfm[torch], CPU-only PyTorch and
  # the TimesFM 2.5 weights.
  # .dockerignore keeps .venv and caches out of the upload as well.
  gcloud builds submit "$RECIPE_DIR" --tag "$AGENT_IMAGE" \
    --ignore-file "${RECIPE_DIR}/.dockerignore" "${R[@]}" \
    --machine-type e2-highcpu-8 --timeout 1800s
fi

step "Agent (private; callers: ${INVOKERS[*]})"
AGENT_URL="https://${AGENT_SERVICE}-${PROJECT_NUMBER}.${REGION}.run.app"
# 4 CPUs and 8 GiB: TimesFM runs in the agent's process, which holds 2 to
# 2.5 GiB once the model is loaded, and the ARIMA baseline uses one worker
# process per CPU minus one (at least one).
gcloud run deploy "$AGENT_SERVICE" --image "$AGENT_IMAGE" "${R[@]}" \
  --service-account "$AGENT_SA" --no-allow-unauthenticated \
  --cpu 4 --memory 8Gi --min-instances 0 --max-instances 1 --session-affinity \
  --timeout 3600 --cpu-boost --quiet \
  --update-env-vars "GOOGLE_CLOUD_PROJECT=${PROJECT},TFA_BUCKET=${BUCKET},APP_URL=${AGENT_URL}"
for m in "${INVOKERS[@]}"; do
  retry gcloud run services add-iam-policy-binding "$AGENT_SERVICE" "${R[@]}" \
    --member "$m" --role roles/run.invoker --quiet >/dev/null
done

step "Access checks"
check_private() {
  local svc=$1 url=$2 policy code
  policy="$(gcloud run services get-iam-policy "$svc" "${R[@]}" --format json)"
  if grep -qE '"(allUsers|allAuthenticatedUsers)"' <<<"$policy"; then
    die "$svc lets allUsers or allAuthenticatedUsers in; remove that binding"
  fi
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 60 "${url}/")"
  case "$code" in
    401 | 403) echo "  $svc refuses anonymous requests (HTTP $code)" ;;
    *) die "$svc answered an anonymous request with HTTP $code" ;;
  esac
}
check_private "$AGENT_SERVICE" "$AGENT_URL"
# Signed-in check of the agent card (starts an instance; can take a minute).
if code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 300 \
  -H "Authorization: Bearer $(gcloud auth print-identity-token 2>/dev/null)" \
  "${AGENT_URL}/a2a/app/.well-known/agent-card.json")" && [ "$code" = 200 ]; then
  echo "  $AGENT_SERVICE answers $ACCOUNT with its agent card (HTTP 200)"
else
  echo "  note: $ACCOUNT got HTTP ${code:-none} for the agent card (expected 200 if it is in TFA_INVOKERS)"
fi

cat <<EOF

Done. The service is private.

Values for .env (local runs against the same project and bucket):
  GOOGLE_CLOUD_PROJECT=${PROJECT}
  TFA_BUCKET=${BUCKET}

Agent: ${AGENT_URL}
  A2A card: ${AGENT_URL}/a2a/app/.well-known/agent-card.json
  Callers send "Authorization: Bearer <Google ID token>". For the ADK web UI,
  open an authenticated local proxy, then http://localhost:8080:
    gcloud run services proxy ${AGENT_SERVICE} --project ${PROJECT} --region ${REGION} --port 8080
EOF
