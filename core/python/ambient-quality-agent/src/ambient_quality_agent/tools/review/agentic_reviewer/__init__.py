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

"""Session reviewer that inspects one trajectory per run using an ADK agent and tools.

`review_document.build_review_document` wraps either an evaluation case
(`agentdata.AgentDataDocument`) or an ATIF document
(`atif.AtifDocument`) in a `ReviewDocument`.
`prompts.build_review_prompt` builds the system instruction and embeds the
document's elided view (using shared limits and stubs from `elided_trajectory`);
`toolsets.build_review_tools` binds the active toolset (`document.toolset`,
defaulting to `prompts.REVIEW_TOOLSET`) with the document's tool copy: by
default `grep` and `read` (`tools.grep_read`), or `query_trajectory`
(`tools.jq`).

Gemini models run at `agent.THINKING_LEVEL` and Claude models
(`agent.CLAUDE_MODEL_PREFIX`) run with adaptive thinking at
`agent.CLAUDE_EFFORT` and prompt caching, both returning thought summaries. The
instruction asks for ``{"findings": [...], "dismissed": [...]}`` when the argon
rules apply (`prompts.ARGON_RULES`, enabled by default for argon models only),
or for ``{"findings": [...]}`` otherwise. `final_answer` reads only
``findings`` from the first reply without a function call.

When the caller passes the reviewed agent's trajectory file store and a Gemini
client for the attachment model, and the trajectory links a stored file, the
reviewer also gets the `ask_about_file` tool (`tools.attachment.AttachmentTool`),
which asks that model about one file. Without a readable file of a type the
attachment model accepts, the review has no such tool.

`extract_findings` returns only the findings of one review; bind it to
a shared client to review many trajectories with one client.

Wiring::

    extract_findings()
        ▼
    reviewer.review_trajectory()
        │ review_document.build_review_document()
        │   ├─► agentdata.AgentDataDocument.from_eval_case()
        │   │     ──► agentdata.list_readable_files()
        │   └─► atif.AtifDocument.from_trajectory()
        │ prompts.build_review_prompt()
        │   ──► prompts.resolve_system_instruction()
        │   ──► ReviewDocument.render_extra_rules()
        │   ──► prompts.render_goal_section()
        │   ──► ReviewDocument.render_elided()
        │ toolsets.build_review_tools()
        │   ──► tools.grep_read.GrepTool(), tools.grep_read.ReadTool()
        │   or  tools.jq.JqQueryTool()
        │ tools.attachment.AttachmentTool()
        │ agent.ReviewLoopController()
        │ agent.build_reviewer_agent()
        │   ──► agent.create_client() (Gemini, no client injected)
        │   ──► LlmAgent(agent._ReviewGemini or agent._ReviewClaude, the
        │         review tools, agent.ReviewLoopController callbacks)
        ▼
    reviewer._run_review()
        ──► reviewer._request_final_reply() ──► Runner.run_async()
        ├─► ReviewLoopController.before_model_callback()
        │     system instruction, pruning (never of ask_about_file results),
        │     forced final answer
        ├─► _ReviewGemini ──► client.aio.models.generate_content()
        │   or _ReviewClaude ──► AsyncAnthropicVertex.messages.create()
        │     (both via agent._call_model_with_timeout_retry())
        ├─► ReviewLoopController.before_tool_callback()  undeclared tool names
        └─► the review tools (calls of one reply run concurrently)
              GrepTool.run_async(), ReadTool.run_async()
                ──► GrepTool.grep(), ReadTool.read() (worker thread)
              or JqQueryTool.run_async()
                ──► JqQueryTool.query_trajectory() (worker thread)
                      ──► jq.run_jq() ──► _jq_worker.py (child process)
                      ──► jq.render_truncation_note()
              and AttachmentTool.run_async()
                ──► TrajectoryFileStore.resolve_object_name(), read_file()
                ──► attachment client.aio.models.generate_content()
        │ final reply ──► final_answer.extract_reply_text()
        ▼
    final_answer.parse_final_text()
        ──► final_answer.extract_raw_findings()
        ──► final_answer.build_findings()
        (no findings JSON: one prompts.TEXT_REASK on the same session)
        │ outcome or error
        ▼
    reviewer._log_review_summary()
"""

from ambient_quality_agent.tools.review.agentic_reviewer.agent import (
    create_client,
)
from ambient_quality_agent.tools.review.agentic_reviewer.agentdata import (
    AgentDataDocument,
)
from ambient_quality_agent.tools.review.agentic_reviewer.atif import (
    AtifDocument,
    AtifTrajectory,
    build_atif_trajectory,
    list_elided_atif_steps,
)
from ambient_quality_agent.tools.review.agentic_reviewer.prompts import (
    ReviewPrompt,
    build_review_prompt,
    render_goal_section,
)
from ambient_quality_agent.tools.review.agentic_reviewer.review_document import (
    ReviewDocument,
    build_review_document,
    resolve_trajectory_id,
)
from ambient_quality_agent.tools.review.agentic_reviewer.reviewer import (
    UnparsableReplyError,
    extract_findings,
    review_trajectory,
)

__all__ = [
    "AgentDataDocument",
    "AtifDocument",
    "AtifTrajectory",
    "ReviewDocument",
    "ReviewPrompt",
    "UnparsableReplyError",
    "build_atif_trajectory",
    "build_review_document",
    "build_review_prompt",
    "create_client",
    "extract_findings",
    "list_elided_atif_steps",
    "render_goal_section",
    "resolve_trajectory_id",
    "review_trajectory",
]
