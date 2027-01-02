# jsonshape

Measures and reads JSON without decoding it, so that a hostile body can be bounded before it costs memory. It assumes input that `encoding/json` accepts as valid.

- A shape check scans the input once without allocating and fails at the first bound it passes. A limit left unset sets no bound, except nesting, which is always refused past 128 levels.
- Raw readers walk an object's members without decoding. Looking up a field returns the last member with exactly that name, which is what `encoding/json` would keep in a map, and keys are compared after unescaping.
