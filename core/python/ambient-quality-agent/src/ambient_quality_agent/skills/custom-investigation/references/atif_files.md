## No selector on this source

This source reads ATIF trajectory files from a GCS prefix or a local directory.
It has no table, so no selector can run over it, and AQuA refuses a custom
investigation that sets one. Investigations sample trajectory files whose
object time falls in the window.
