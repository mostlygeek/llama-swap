package main

import (
	"fmt"
	"html"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Every animation is a CSS keyframe on one shared clock, so the whole SVG
// can be scrubbed frame by frame with document.getAnimations() to render
// video (see frames.mjs). Scenes are timed in timeline units from 0 to T;
// the clock plays them over Play seconds, so Play/T slows everything evenly.
const (
	T    = 60.0
	Play = 120.0
	W    = 1280.0
	H    = 720.0
	HZ   = 455.0 // horizon line of the backdrop
	EASE = "cubic-bezier(.2,.9,.25,1)"
	LIN  = "linear"
)

type kv struct{ k, v string }

// frame is one keyframe. e is the easing towards the next keyframe; empty
// means the animation's default.
type frame struct {
	t float64
	e string
	p []kv
}

func pairs(kvs []string) []kv {
	if len(kvs)%2 != 0 {
		panic("odd number of keyframe properties")
	}
	out := make([]kv, 0, len(kvs)/2)
	for i := 0; i < len(kvs); i += 2 {
		out = append(out, kv{kvs[i], kvs[i+1]})
	}
	return out
}

// F builds a keyframe from property/value pairs.
func F(t float64, kvs ...string) frame { return frame{t: t, p: pairs(kvs)} }

// FE builds a keyframe with an explicit easing to the next keyframe.
func FE(t float64, e string, kvs ...string) frame { return frame{t: t, e: e, p: pairs(kvs)} }

// n formats a number for SVG/CSS output.
func n(v float64) string {
	v = math.Round(v*1000) / 1000
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func px(v float64) string { return n(v) + "px" }

type builder struct {
	th      theme
	css     []string
	nextID  int
	rawCSS  []string
	rawSeen map[string]bool
}

func newBuilder(th theme) *builder {
	return &builder{th: th, rawSeen: map[string]bool{}}
}

func (b *builder) id(prefix string) string {
	b.nextID++
	return fmt.Sprintf("%s%d", prefix, b.nextID)
}

// addCSS adds a named, free running rule (not tied to the shared clock) once.
func (b *builder) addCSS(name, rule string) {
	if !b.rawSeen[name] {
		b.rawSeen[name] = true
		b.rawCSS = append(b.rawCSS, rule)
	}
}

func pct(t float64) string {
	return fmt.Sprintf("%.4f%%", math.Max(0, math.Min(100, t/T*100)))
}

// animO registers a keyframe animation and returns its class name. The first
// and last values are held before the first and after the last keyframe.
func (b *builder) animO(origin, ease string, frames ...frame) string {
	fr := append([]frame(nil), frames...)
	sort.SliceStable(fr, func(i, j int) bool { return fr[i].t < fr[j].t })
	if fr[0].t > 0 {
		fr = append([]frame{{t: 0, p: fr[0].p}}, fr...)
	}
	if last := fr[len(fr)-1]; last.t < T {
		fr = append(fr, frame{t: T, p: last.p})
	}
	name := b.id("a")
	var body strings.Builder
	for _, f := range fr {
		e := f.e
		if e == "" {
			e = ease
		}
		props := make([]string, len(f.p))
		for i, p := range f.p {
			props[i] = p.k + ":" + p.v
		}
		fmt.Fprintf(&body, "%s{%s;animation-timing-function:%s}", pct(f.t), strings.Join(props, ";"), e)
	}
	b.css = append(b.css, fmt.Sprintf("@keyframes %s{%s}", name, body.String()))
	b.css = append(b.css, fmt.Sprintf(".%s{animation:%s %ss infinite both;transform-box:fill-box;transform-origin:%s}",
		name, name, n(Play), origin))
	return name
}

func (b *builder) anim(frames ...frame) string { return b.animO("center", EASE, frames...) }

// L holds the optional settings of life. Zero values pick the defaults.
type L struct {
	Fi, Fo           float64
	Enter, Exit, Mid string
	Origin           string
}

// life fades an element in at t0 and out at t1, optionally moving it from
// Enter to Mid and on to Exit transforms.
func (b *builder) life(t0, t1 float64, o L) string {
	if o.Fi == 0 {
		o.Fi = 0.18
	}
	if o.Fo == 0 {
		o.Fo = 0.15
	}
	for _, p := range []*string{&o.Enter, &o.Exit, &o.Mid} {
		if *p == "" {
			*p = "none"
		}
	}
	if o.Origin == "" {
		o.Origin = "center"
	}
	var f []frame
	if t0 <= 0 {
		f = append(f, F(0, "opacity", "1", "transform", o.Mid))
	} else {
		f = append(f, F(0, "opacity", "0", "transform", o.Enter),
			F(t0-0.001, "opacity", "0", "transform", o.Enter), F(t0, "opacity", "0", "transform", o.Enter),
			F(t0+o.Fi, "opacity", "1", "transform", o.Mid))
	}
	if t1 < T {
		f = append(f, F(t1-o.Fo, "opacity", "1", "transform", o.Mid), F(t1, "opacity", "0", "transform", o.Exit),
			F(t1+0.001, "opacity", "0", "transform", o.Enter))
	}
	return b.animO(o.Origin, EASE, f...)
}

// lf is life with only fade times.
func (b *builder) lf(t0, t1, fi, fo float64) string { return b.life(t0, t1, L{Fi: fi, Fo: fo}) }

// onoff is a hard cut: visible from t0 until t1.
func (b *builder) onoff(t0, t1 float64) string {
	var f []frame
	if t0 <= 0 {
		f = append(f, FE(0, LIN, "opacity", "1"))
	} else {
		f = append(f, FE(0, LIN, "opacity", "0"), FE(math.Max(0, t0-0.001), LIN, "opacity", "0"), FE(t0, LIN, "opacity", "1"))
	}
	if t1 < T {
		f = append(f, FE(t1-0.001, LIN, "opacity", "1"), FE(t1, LIN, "opacity", "0"))
	}
	return b.anim(f...)
}

// g wraps content in a group carrying an animation class.
func g(content, cls string) string {
	if cls == "" {
		return content
	}
	return `<g class="` + cls + `">` + content + `</g>`
}

func gAt(content, cls string, x, y float64) string {
	return fmt.Sprintf(`<g transform="translate(%s,%s)">%s</g>`, n(x), n(y), g(content, cls))
}

const monoFamily = ` font-family="ui-monospace,SFMono-Regular,Menlo,Consolas,monospace"`

func textRaw(x, y float64, body string, size float64, fill string, weight int, anchor string, mono bool, extra string) string {
	fam := ""
	if mono {
		fam = monoFamily
	}
	if anchor == "" {
		anchor = "start"
	}
	return fmt.Sprintf(`<text x="%s" y="%s" font-size="%s" fill="%s" font-weight="%d" text-anchor="%s"%s %s>%s</text>`,
		n(x), n(y), n(size), fill, weight, anchor, fam, extra, body)
}

func text(x, y float64, s string, size float64, fill string, weight int, anchor string, mono bool, extra string) string {
	return textRaw(x, y, html.EscapeString(s), size, fill, weight, anchor, mono, extra)
}

// rect draws a rounded rectangle; an empty stroke draws none.
func rect(x, y, w, h float64, fill string, rx float64, stroke string, sw float64, extra string) string {
	st := ""
	if stroke != "" {
		st = fmt.Sprintf(` stroke="%s" stroke-width="%s"`, stroke, n(sw))
	}
	return fmt.Sprintf(`<rect x="%s" y="%s" width="%s" height="%s" rx="%s" fill="%s"%s %s/>`,
		n(x), n(y), n(w), n(h), n(rx), fill, st, extra)
}

// rich turns *word* into a highlighted tspan.
func rich(s, hl string) string {
	var out strings.Builder
	on := false
	for _, part := range strings.Split(s, "*") {
		if part != "" {
			if on {
				fmt.Fprintf(&out, `<tspan fill="%s">%s</tspan>`, hl, html.EscapeString(part))
			} else {
				out.WriteString(html.EscapeString(part))
			}
		}
		on = !on
	}
	return out.String()
}

// reveal is a typewriter: a background coloured cover slides off the
// content in steps.
func (b *builder) reveal(x, y, w, h, t0, dur float64, steps int, content, bg string) string {
	cid := b.id("c")
	cover := b.animO("left", EASE,
		FE(t0, fmt.Sprintf("steps(%d,end)", max(1, steps)), "transform", "translateX(0px)"),
		F(t0+dur, "transform", "translateX("+px(w+4)+")"))
	return fmt.Sprintf(`<clipPath id="%s"><rect x="%s" y="%s" width="%s" height="%s"/></clipPath>`+
		`<g clip-path="url(#%s)">%s<rect class="%s" x="%s" y="%s" width="%s" height="%s" fill="%s"/></g>`,
		cid, n(x-2), n(y), n(w+4), n(h), cid, content, cover, n(x-2), n(y), n(w+6), n(h), bg)
}

func (b *builder) typed(x, y float64, s string, t0, cps, size float64, fill, bg string, weight int, mono bool) string {
	cw := size * 0.53
	if mono {
		cw = size * 0.61
	}
	chars := len([]rune(s))
	w := float64(chars) * cw
	dur := math.Max(0.05, float64(chars)/cps)
	body := text(x, y, s, size, fill, weight, "", mono, "")
	return b.reveal(x, y-size, w, size*1.45, t0, dur, chars, body, bg)
}

// counter shows values one after another, dt seconds each; the last stays
// until tEnd.
func (b *builder) counter(x, y float64, values []string, t0, dt, size float64, fill string, weight int, anchor string, tEnd float64) string {
	var out strings.Builder
	for i, v := range values {
		a := t0 + float64(i)*dt
		e := tEnd
		if i < len(values)-1 {
			e = t0 + float64(i+1)*dt
		}
		out.WriteString(g(text(x, y, v, size, fill, weight, anchor, false, ""), b.onoff(a, e)))
	}
	return out.String()
}

func (b *builder) flash(t, peak, d float64, color string) string {
	c := b.anim(FE(t-0.01, LIN, "opacity", "0"), FE(t, "ease-out", "opacity", n(peak)), F(t+d, "opacity", "0"))
	return fmt.Sprintf(`<rect class="%s" width="%s" height="%s" fill="%s" pointer-events="none"/>`, c, n(W), n(H), color)
}

// punch is a slow camera push-in over a scene.
func (b *builder) punch(t0, t1, amount float64) string {
	return b.anim(FE(t0, LIN, "transform", "scale(1)"), F(t1, "transform", "scale("+n(amount)+")"))
}

func (b *builder) shake(t, d, amp float64) string {
	f := []frame{FE(t-0.01, LIN, "transform", "translate(0px,0px)")}
	const k = 9
	for i := 1; i <= k; i++ {
		a := amp * (1 - float64(i)/k)
		dx := -a
		if i%2 != 0 {
			dx = a
		}
		dy := a * 0.6
		if i%3 != 0 {
			dy = -a * 0.6
		}
		f = append(f, FE(t+d*float64(i)/k, LIN, "transform", fmt.Sprintf("translate(%.1fpx,%.1fpx)", dx, dy)))
	}
	return b.anim(f...)
}

// glitch adds RGB split copies of content that jitter for d seconds.
func (b *builder) glitch(t, d float64, content string) string {
	var out strings.Builder
	for _, c := range []struct {
		col string
		sx  int
	}{{b.th.Pink, 1}, {b.th.Blue, -1}} {
		f := []frame{FE(t-0.01, "steps(1,end)", "opacity", "0", "transform", "translate(0px,0px)")}
		for i := 0; i < 8; i++ {
			dy := 3
			if i%2 != 0 {
				dy = -3
			}
			f = append(f, FE(t+d*float64(i)/8, "steps(1,end)", "opacity", ".85",
				"transform", fmt.Sprintf("translate(%dpx,%dpx)", c.sx*(9-i), dy)))
		}
		f = append(f, F(t+d, "opacity", "0", "transform", "translate(0px,0px)"))
		out.WriteString(g(`<g fill="`+c.col+`">`+strings.ReplaceAll(content, "fill=", "data-f=")+`</g>`, b.anim(f...)))
	}
	return out.String()
}
