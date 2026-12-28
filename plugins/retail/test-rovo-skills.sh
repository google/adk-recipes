#!/usr/bin/env bash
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

# Run from plugins/retail with "make test-rovo-skills".
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
unset MAKEFLAGS MAKEOVERRIDES MFLAGS
export HOME="$tmp/test home"
dest="$HOME/.rovo/skills"

make install-rovo-skills
make install-rovo-skills
for skill in product-search virtual-tryon; do
  test -L "$dest/retail-$skill"
  test "$dest/retail-$skill/SKILL.md" -ef "skills/$skill/SKILL.md"
done
test ! -e "$HOME/.gemini"
test ! -e "$HOME/.agents"

target="$dest/retail-product-search"
unlink "$target"
mkdir "$target"
echo custom > "$target/SKILL.md"
make install-rovo-skills
grep -qx custom "$target/SKILL.md"
test ! -e "$target/product-search"

target="$dest/retail-virtual-tryon"
unlink "$target"
ln -s missing "$target"
make install-rovo-skills
test "$(readlink "$target")" = missing
