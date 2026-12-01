package guardort

// embeddedPins is absent from ordinary development builds. Only the release
// build writes the generated guardort_release manifest after measuring the
// signed helper pair; without it Guard stays on the in-process Go path.
func embeddedPins() (artifactPins, bool) { return artifactPins{}, false }
