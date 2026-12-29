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

"""The opening prompt of a root-cause diagnosis chat.

A chat started from an insight card opens with
``Diagnose insight <insight_id> ("<label>") …``. Both the engine, which lists
chats from its task store, and the dashboard, which reads them from the jobs
bucket, read the insight ID back from that prompt when the message carries no
``insight_id`` metadata.
"""

from __future__ import annotations

import re

_RCA_PROMPT_PREFIX = re.compile(r'^Diagnose insight (\S+) \("')


def parse_insight_id_from_prompt(text: str | None) -> str | None:
    """Parses the insight ID from an opening root-cause diagnosis prompt.

    Args:
        text: First user message text, or None.

    Returns:
        The insight ID, or None if the text is not a diagnosis prompt.
    """
    if not text:
        return None
    match = _RCA_PROMPT_PREFIX.match(text.strip())
    return match.group(1) if match else None
