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

"""ATIF format package for the session reviewer.

Splits the ATIF review support by responsibility:

- `trajectory`: `AtifTrajectory`, `build_atif_trajectory`, and document
  predicates (`has_*`, `list_agent_names`).
- `prompts`: ATIF prompt texts, tool copy, `resolve_atif_instruction_slots`,
  and `render_check_rule`.
- `elider`: `_AtifElider`, `render_elided_atif`, and `list_elided_atif_steps`.
- `document`: `AtifDocument`, the `ReviewDocument` adapter combining them.

Wiring::

    build_atif_trajectory()
        ──► aqua_atif.build_reviewer_document()
        ──► aqua_atif.list_disabled_checks()
        ──► aqua_atif.list_placed_markers()
    AtifDocument.from_trajectory()
        ├─► resolve_instruction_slots() ──► prompts.resolve_atif_instruction_slots()
        ├─► render_extra_rules() ──► prompts.render_check_rule(), trajectory.has_*()
        ├─► render_elided() ──► elider.render_elided_atif()
        └─► tool_copy = prompts.ATIF_TOOL_COPY
"""

from ambient_quality_agent.tools.review.agentic_reviewer.atif.document import (
    AtifDocument,
)
from ambient_quality_agent.tools.review.agentic_reviewer.atif.elider import (
    list_elided_atif_steps,
    render_elided_atif,
)
from ambient_quality_agent.tools.review.agentic_reviewer.atif.prompts import (
    ATIF_GREP_READ_COPY,
    ATIF_JQ_EXAMPLES,
    ATIF_TOOL_COPY,
    render_check_rule,
    resolve_atif_instruction_slots,
)
from ambient_quality_agent.tools.review.agentic_reviewer.atif.trajectory import (
    AtifTrajectory,
    build_atif_trajectory,
    has_attachment,
    has_bridge_content,
    has_copied_context,
    has_missing_data,
    has_recorded_schemas,
    has_replace_boundary,
    list_agent_names,
)

__all__ = [
    "ATIF_GREP_READ_COPY",
    "ATIF_JQ_EXAMPLES",
    "ATIF_TOOL_COPY",
    "AtifDocument",
    "AtifTrajectory",
    "build_atif_trajectory",
    "has_attachment",
    "has_bridge_content",
    "has_copied_context",
    "has_missing_data",
    "has_recorded_schemas",
    "has_replace_boundary",
    "list_agent_names",
    "list_elided_atif_steps",
    "render_check_rule",
    "render_elided_atif",
    "resolve_atif_instruction_slots",
]
