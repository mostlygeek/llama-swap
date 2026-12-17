package grant

// FullAccess is what the allow and apiKeys auth hooks give: every route and
// model, and every header flag. It is a fixed list, not a wildcard, so a
// grant kind added later is not part of it until it is added here.
var FullAccess = List{Inference, Operator, Upstream, Model("**"), AllowHeaderFlag("*")}
