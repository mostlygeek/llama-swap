package grant

// Upstream allows the passthroughs to an upstream's own web UI and API:
// /upstream/<model>/, /comfyui/ and /audiocpp/. A request also needs a Model
// grant for the model it reaches.
var Upstream = flag("upstream")
