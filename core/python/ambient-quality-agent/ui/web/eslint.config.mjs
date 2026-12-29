// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import eslint from "@eslint/js";
import angular from "angular-eslint";
import tseslint from "typescript-eslint";

const FEATURES = [
  "home",
  "insights",
  "investigations",
  "trajectories",
  "config",
  "chat",
];

const NO_BYPASS_SECURITY_RULE = [
  "error",
  {
    selector:
      "MemberExpression[property.name=/^bypassSecurityTrust(Html|Script|Style|Url|ResourceUrl)$/]",
    message:
      "Do not use DomSanitizer.bypassSecurityTrust*. Use safevalues (sanitizeHtml / setElementInnerHtml) or native DOM APIs compatible with Trusted Types.",
  },
];

export default tseslint.config(
  {
    ignores: [
      ".angular/**",
      "node_modules/**",
      "out-tsc/**",
      "../static_v2/**",
      "src/app/api/schema.d.ts",
    ],
  },
  {
    files: ["src/**/*.ts"],
    extends: [
      eslint.configs.recommended,
      ...tseslint.configs.recommended,
      ...angular.configs.tsRecommended,
    ],
    processor: angular.processInlineTemplates,
    rules: {
      "@angular-eslint/directive-selector": [
        "error",
        { type: "attribute", prefix: "aqua", style: "camelCase" },
      ],
      "@angular-eslint/component-selector": [
        "error",
        { type: "element", prefix: "aqua", style: "kebab-case" },
      ],
      "@typescript-eslint/no-unused-vars": [
        "error",
        { argsIgnorePattern: "^_", varsIgnorePattern: "^_" },
      ],
      "no-restricted-syntax": NO_BYPASS_SECURITY_RULE,
    },
  },
  {
    files: ["src/**/*.html"],
    extends: [
      ...angular.configs.templateRecommended,
      ...angular.configs.templateAccessibility,
    ],
    rules: {},
  },
  // Boundary 1: lib/ must remain 100% framework-free (no @angular/*, no upper layers).
  {
    files: ["src/app/lib/**/*.ts"],
    rules: {
      "no-restricted-imports": [
        "error",
        {
          patterns: [
            {
              group: ["@angular/*"],
              message: "src/app/lib/ must stay framework-free (no @angular/*).",
            },
            {
              group: [
                "**/shell/**",
                "**/features/**",
                "**/data/**",
                "**/api/**",
                "**/shared/**",
                "**/design/**",
              ],
              message:
                "src/app/lib/ is the lowest layer and cannot import upper layers.",
            },
          ],
        },
      ],
    },
  },
  // Boundary 2: api/ may only depend on lib/ and @angular/common/http / @angular/core.
  {
    files: ["src/app/api/**/*.ts"],
    rules: {
      "no-restricted-imports": [
        "error",
        {
          patterns: [
            {
              group: [
                "**/shell/**",
                "**/features/**",
                "**/data/**",
                "**/shared/**",
                "**/design/**",
              ],
              message:
                "src/app/api/ cannot import shell/, features/, data/, shared/, or design/.",
            },
          ],
        },
      ],
    },
  },
  // Boundary 3: data/ may depend on api/ and lib/, never shell/, features/, shared/, or design/.
  {
    files: ["src/app/data/**/*.ts"],
    rules: {
      "no-restricted-imports": [
        "error",
        {
          patterns: [
            {
              group: [
                "**/shell/**",
                "**/features/**",
                "**/shared/**",
                "**/design/**",
              ],
              message:
                "src/app/data/ cannot import shell/, features/, shared/, or design/.",
            },
          ],
        },
      ],
    },
  },
  // Boundary 4: shared/ and design/ may depend on data/, api/, lib/, never shell/ or features/.
  {
    files: ["src/app/shared/**/*.ts", "src/app/design/**/*.ts"],
    rules: {
      "no-restricted-imports": [
        "error",
        {
          patterns: [
            {
              group: ["**/shell/**", "**/features/**"],
              message:
                "src/app/shared/ and src/app/design/ cannot import shell/ or features/.",
            },
          ],
        },
      ],
    },
  },
  // Boundary 5: features/<x> may never import shell/ or any other feature/<y>.
  ...FEATURES.map((feature) => ({
    files: [`src/app/features/${feature}/**/*.ts`],
    rules: {
      "no-restricted-imports": [
        "error",
        {
          patterns: [
            {
              group: ["**/shell/**"],
              message:
                "Features cannot import shell/ (one-way: shell -> features).",
            },
            ...FEATURES.filter((other) => other !== feature).map((other) => ({
              group: [
                `**/features/${other}/**`,
                `../${other}/**`,
                `../${other}`,
              ],
              message: `Cross-feature import from "${feature}" to "${other}" is forbidden. Move shared code to data/ or shared/.`,
            })),
          ],
        },
      ],
    },
  })),
);
