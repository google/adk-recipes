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

"""`AgentData` format package for the session reviewer.

Splits `AgentData` review support by responsibility:

- `trajectory`: `build_trajectory_json`, predicates (`has_*`), and
  `list_readable_files`.
- `elider`: `_AgentDataElider` and `render_elided_agent_data`.
- `document`: `AgentDataDocument`, the `ReviewDocument` adapter combining them.

Wiring::

    AgentDataDocument.from_eval_case()
        ──► trajectory.build_trajectory_json()
        ──► trajectory.list_readable_files()
    AgentDataDocument.render_extra_rules()
        ──► trajectory.has_recorded_schemas(), trajectory.has_attachment()
    AgentDataDocument.render_elided()
        ──► elider.render_elided_agent_data()
"""

from ambient_quality_agent.tools.review.agentic_reviewer.agentdata.document import (
    AgentDataDocument,
)
from ambient_quality_agent.tools.review.agentic_reviewer.agentdata.elider import (
    render_elided_agent_data,
)
from ambient_quality_agent.tools.review.agentic_reviewer.agentdata.trajectory import (
    TEXT_WRAPPER_NOTE,
    build_trajectory_json,
    has_attachment,
    has_recorded_schemas,
    has_tool_schema,
    list_readable_files,
)

__all__ = [
    "TEXT_WRAPPER_NOTE",
    "AgentDataDocument",
    "build_trajectory_json",
    "has_attachment",
    "has_recorded_schemas",
    "has_tool_schema",
    "list_readable_files",
    "render_elided_agent_data",
]
