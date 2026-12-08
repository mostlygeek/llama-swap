package grant

// Root allows everything, including kinds added later. Has checks it first.
// Hooks give it to credentials with full access.
var Root = flag("root")
