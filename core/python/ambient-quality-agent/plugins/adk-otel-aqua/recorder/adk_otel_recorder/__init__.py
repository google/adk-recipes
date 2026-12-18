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


"""Records the telemetry of real ADK agent runs for the converter tests.

`recordings` and `record` use only the standard library and run on the host.
`determinism`, `otel_spans_to_all_spans_bq_rows` and
`otel_log_records_to_cloud_logging_entries` need only the OpenTelemetry SDK, so
the tests import them too. The other modules need ADK, the GenAI
instrumentation or fsspec, and run only inside the venv of a recorder pair.
"""
