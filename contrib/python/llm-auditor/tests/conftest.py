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
"""Seed test environment from .env (if present) and .env.example defaults.

Pytest loads this file before collecting test modules so unit tests run cleanly
in CI without a local .env file while still respecting local .env overrides.
"""

import os
from pathlib import Path

from dotenv import dotenv_values

_RECIPE_ROOT = Path(__file__).resolve().parents[1]
for _env_file in (_RECIPE_ROOT / ".env", _RECIPE_ROOT / ".env.example"):
    if _env_file.is_file():
        for _key, _value in dotenv_values(_env_file).items():
            if _value and _key not in os.environ:
                os.environ[_key] = _value
