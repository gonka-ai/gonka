# Agent guidelines

## Code comments

- Do not describe what the code does. Names and structure carry that.
- Comment only a non-obvious reason (why, not what), in one line where possible.
- Background, incident history and design rationale go to the spec, not to comments. Specs live under `proposals/<area>/`; PoC specs are in `proposals/poc/dev/`.
- Reference the spec from code in one line instead of restating it: `// Spec: proposals/<area>/<file>.md.`
- Do not add or rewrite comments in code you did not change.
