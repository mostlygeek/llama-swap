package grant

// Inference allows the model endpoints (/v1/chat/completions, /v1/models,
// ...). A request also needs a Model grant for the model it asks for.
var Inference = flag("inference")
