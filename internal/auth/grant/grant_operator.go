package grant

// Operator allows running llama-swap: the web UI, /api/*, /logs, /metrics,
// /running and /unload. It is not limited by Model grants, so an operator can
// see and unload every model.
var Operator = flag("operator")
