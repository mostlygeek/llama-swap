package grant

// SkipCapture keeps a request and its response out of the capture store,
// without the request sending any header. It is not part of FullAccess.
var SkipCapture = flag("skipCapture")
