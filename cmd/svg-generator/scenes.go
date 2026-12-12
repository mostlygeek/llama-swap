package main

import (
	"fmt"
	"html"
	"math"
	"strings"
)

// Timeline (seconds): hook 0-7, then five chapters each opened by a slam at
// the times in chapters.
type chapterDef struct {
	t     float64
	title string
}

var chapters = []chapterDef{
	{7.0, "EASY TO DEPLOY"}, {18.0, "ANY LOCAL AI SERVER"}, {29.0, "METRICS & CAPTURES"},
	{40.0, "BUILT-IN PLAYGROUND"}, {50.0, "EASY TO INSTALL"},
}

type caption struct {
	t0, t1 float64
	s      string
}

var captions = []caption{
	{0.2, 1.0, "6 models."}, {1.0, 1.7, "*1* GPU."}, {1.7, 3.0, "And a port for *every single one.*"},
	{3.9, 5.6, "One endpoint. *Every model.*"}, {5.6, 7.0, "60 seconds. *Don't skip #3.*"},
	{7.9, 9.9, "Install it. Point it at *one YAML file.*"}, {9.9, 12.3, "That's it. *Zero dependencies.*"},
	{12.45, 14.2, "Your app asks for *gemma-3*…"}, {14.2, 16.2, "llama-swap *swaps it in.* Automatically."},
	{16.2, 18.0, "No restarts. *No port juggling.*"},
	{19.0, 22.4, "llama.cpp. vLLM. whisper. *ComfyUI.*"}, {22.4, 24.0, "Speaks OpenAI or Anthropic? *It swaps.*"},
	{24.0, 25.6, "Chat. Images. Speech. *Rerank.*"}, {25.6, 27.0, "Future proof. *Swap servers too.*"},
	{29.9, 32.2, "Every token. *Counted.*"}, {32.2, 34.2, "Cached vs fresh. *Per model.*"},
	{34.2, 36.9, "Every request. *Live.*"}, {36.9, 40.0, "Every request *and response.* Captured."},
	{40.9, 42.7, "Pick a model. *Ask anything.*"}, {42.7, 46.4, "Watch it stream. *Token by token.*"},
	{46.4, 50.0, "Images. Speech. Realtime. *One tab away.*"},
	{50.9, 53.2, "Homebrew. WinGet. Docker."}, {53.2, 56.0, "Binaries. Source. *Easy.*"},
	{56.2, 58.0, "Link's right below."}, {58.0, 59.55, "*Go swap something.*"},
}

const (
	panelStroke = "#4d3b6e"
	dimText     = "#7d6f99"
	darkInk     = "#1a0b2e"
	hubFill     = "#1e0f38"
	amberFill   = "#241d08"
	greenFill   = "#06210f"
	paneFill    = "#140d22"
)

func ternary(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

func (b *builder) window(x, y, w, h float64, title, fill string) string {
	s := rect(x, y, w, h, fill, 14, panelStroke, 1.2, "") +
		fmt.Sprintf(`<path d="M%s %sH%s" stroke="#27272a"/>`, n(x), n(y+36), n(x+w))
	for i, c := range []string{"#ff5f57", "#febc2e", "#28c840"} {
		s += fmt.Sprintf(`<circle cx="%s" cy="%s" r="5.5" fill="%s"/>`, n(x+20+float64(i)*18), n(y+18), c)
	}
	if title != "" {
		s += text(x+w/2, y+23, title, 14, b.th.Muted, 600, "middle", true, "")
	}
	return s
}

func (b *builder) chip(x, y, w, h float64, label, dot, fill string, size float64, stroke string) string {
	rx := 12.0
	if h < 60 {
		rx = h / 2
	}
	return rect(x, y, w, h, fill, rx, stroke, 1.4, "") +
		fmt.Sprintf(`<circle cx="%s" cy="%s" r="6" fill="%s"/>`, n(x+22), n(y+h/2), dot) +
		text(x+38, y+h/2+size*0.36, label, size, b.th.FG, 650, "", false, "")
}

// chapterSlam is the full screen card that opens chapter num, ~0.9s long.
func (b *builder) chapterSlam(t float64, num int, title string) string {
	th := b.th
	color := th.Teal
	a := t + 0.92
	bg := b.lf(t, a, 0.05, 0.12)
	big := b.anim(F(t, "opacity", "0", "transform", "scale(2.3)"), F(t+0.16, "opacity", "1", "transform", "scale(1)"),
		F(a-0.18, "opacity", "1", "transform", "scale(1.06)"),
		F(a, "opacity", "0", "transform", "scale(1.06) translateX(-140px)"))
	ttl := b.anim(F(t+0.08, "opacity", "0", "transform", "translateY(40px)"),
		F(t+0.26, "opacity", "1", "transform", "translateY(0px)"),
		F(a-0.18, "opacity", "1", "transform", "translateX(0px)"),
		F(a, "opacity", "0", "transform", "translateX(220px)"))
	bar := b.animO("left", EASE, F(t+0.1, "transform", "scaleX(0)"), F(t+0.4, "transform", "scaleX(1)"),
		F(a-0.1, "transform", "scaleX(1)"), F(a, "transform", "scaleX(0)"))
	label := fmt.Sprintf("#%d", num)
	s := `<g class="` + bg + `">` + b.backdrop(1, 0)
	s += g(text(640, 360, label, 300, "none", 900, "middle", false, `stroke="`+color+`" stroke-width="16" stroke-opacity=".22"`)+
		text(640, 360, label, 300, "none", 900, "middle", false, `stroke="`+color+`" stroke-width="5"`), big)
	if th.Name == "hackers" {
		s += b.glitch(t+0.1, 0.35, text(640, 470, title, 64, th.FG, 900, "middle", false, `letter-spacing="-1.5"`))
	}
	s += g(text(640, 470, title, 64, th.FG, 900, "middle", false,
		`letter-spacing="-1.5" stroke="#0d0817" stroke-width="8" paint-order="stroke"`), ttl)
	s += g(`<rect x="440" y="495" width="400" height="8" rx="4" fill="`+color+`"/>`, bar)
	s += text(640, 545, fmt.Sprintf("%d / 5", num), 22, th.Muted, 700, "middle", true, "")
	s += "</g>"
	return s + b.flash(t, 0.35, 0.16, "#fff")
}

// uiFrame recreates the llama-swap web UI shell in dark mode.
func (b *builder) uiFrame(x, y, w, h float64, active, crumb string) string {
	th := b.th
	s := rect(x, y, w, h, th.BG, 14, panelStroke, 1.4, "")
	s += fmt.Sprintf(`<path d="M%s %sV%s" stroke="%s"/>`, n(x+200), n(y), n(y+h), th.Border)
	s += fmt.Sprintf(`<circle cx="%s" cy="%s" r="6" fill="%s"/>`, n(x+22), n(y+28), th.Green)
	s += text(x+38, y+34, "llama-swap", 18, th.FG, 800, "", false, "")
	for i, it := range []string{"Activity", "Playground", "Models", "Logs", "Performance", "Hardware"} {
		yy := y + 70 + float64(i)*34
		on := it == active
		if on {
			s += rect(x+10, yy-20, 180, 30, "#2a1d40", 7, "", 0, "")
			s += fmt.Sprintf(`<rect x="%s" y="%s" width="3" height="30" rx="1.5" fill="%s"/>`, n(x+10), n(yy-20), th.Teal)
		}
		weight := 500
		if on {
			weight = 600
		}
		s += text(x+26, yy, it, 15, ternary(on, th.FG, th.Muted), weight, "", false, "")
	}
	for i, m := range []string{"gpt-oss-120b", "qwen3-coder-30b", "gemma-3-27b", "whisper-large-v3", "flux-schnell"} {
		yy := y + 290 + float64(i)*26
		s += fmt.Sprintf(`<circle cx="%s" cy="%s" r="3.5" fill="%s"/>`, n(x+30), n(yy-5), ternary(i == 0, th.Green, "#5a4d75"))
		s += text(x+42, yy, m, 13, th.Muted, 500, "", false, "")
	}
	s += fmt.Sprintf(`<path d="M%s %sH%s" stroke="%s"/>`, n(x+200), n(y+50), n(x+w), th.Border)
	s += text(x+222, y+32, crumb, 15, th.FG, 700, "", false, "")
	return s
}

func (b *builder) drawPath(d, cls, stroke string, width float64) string {
	return fmt.Sprintf(`<path class="%s" d="%s" pathLength="1" stroke-dasharray="1" fill="none" stroke="%s" stroke-width="%s"/>`,
		cls, d, stroke, n(width))
}

func (b *builder) sceneHook() string {
	th := b.th
	const end = 5.6
	models := [][2]string{{"qwen3-coder-30b", ":8001"}, {"gemma-3-27b", ":8002"}, {"gpt-oss-120b", ":8003"},
		{"whisper-large-v3", ":8004"}, {"flux-schnell", ":8005"}, {"llama-3.1-8b", ":8006"}}
	cam := b.punch(0, 3.0, 1.05)
	s := g(rect(90, 300, 210, 96, th.Card, 14, panelStroke, 1.5, "")+text(195, 343, "Your app", 24, th.FG, 800, "middle", false, "")+
		text(195, 372, "chat · agents · IDE", 15, th.Muted, 500, "middle", false, ""),
		b.life(0.05, end, L{Enter: "translateX(-40px)"}))
	var red, clean strings.Builder
	for i, m := range models {
		fi := float64(i)
		y := 92 + fi*84
		cy := y + 28
		d := fmt.Sprintf("M300 348 C 520 %s, 600 %s, 850 %s", n(348+(fi-2.5)*70), n(cy-(fi-2.5)*60), n(cy))
		draw := b.anim(F(1.55+fi*0.07, "stroke-dashoffset", "1"), F(1.95+fi*0.07, "stroke-dashoffset", "0"))
		fade := b.lf(1.55, 3.85, 0.01, 0.25)
		blink := b.anim(FE(2.2+fi*.05, LIN, "opacity", "1"), FE(2.32+fi*.05, LIN, "opacity", ".25"),
			FE(2.44+fi*.05, LIN, "opacity", "1"), FE(2.56+fi*.05, LIN, "opacity", ".25"), F(2.68+fi*.05, "opacity", "1"))
		red.WriteString(g(b.drawPath(d, draw, th.Red, 3), fade))
		badge := g(rect(760, y+12, 70, 32, "#2e0a1c", 8, th.Red, 1.2, "")+text(795, y+34, m[1], 16, "#ff8fb1", 800, "middle", true, ""),
			b.lf(1.7+fi*0.07, 3.85, 0.1, 0.2))
		red.WriteString(g(badge, blink))
		d2 := fmt.Sprintf("M760 348 C 800 348, 800 %s, 850 %s", n(cy), n(cy))
		draw2 := b.anim(F(4.05+fi*0.05, "stroke-dashoffset", "1"), F(4.45+fi*0.05, "stroke-dashoffset", "0"))
		clean.WriteString(g(b.drawPath(d2, draw2, th.Teal, 2.5), b.life(4.0, end, L{Fi: 0.01})))
		dot := ternary(i == 0, th.Green, "#5a4d75")
		s += g(b.chip(850, y, 330, 56, m[0], dot, th.Card, 20, th.Border),
			b.life(0.15+fi*0.11, end, L{Fi: 0.25, Enter: "translateY(-60px) scale(.9)"}))
	}
	s += red.String() + clean.String()
	hub := rect(520, 300, 240, 96, hubFill, 16, th.Teal, 2.5, "") +
		text(640, 343, "llama-swap", 28, th.FG, 900, "middle", false, "") +
		text(640, 373, "one endpoint", 16, th.Teal, 700, "middle", true, "")
	s += g(rect(512, 292, 256, 112, "none", 20, th.Teal, 8, `stroke-opacity=".2"`)+hub,
		b.life(3.85, end, L{Fi: 0.25, Enter: "scale(.3)", Mid: "scale(1)"}))
	draw3 := b.anim(F(3.95, "stroke-dashoffset", "1"), F(4.2, "stroke-dashoffset", "0"))
	s += g(fmt.Sprintf(`<path class="%s" d="M300 348 H520" pathLength="1" stroke-dasharray="1" stroke="%s" stroke-width="4"/>`, draw3, th.Teal),
		b.life(3.9, end, L{Fi: 0.01}))
	pk := b.anim(FE(4.3, LIN, "transform", "translateX(0px)", "opacity", "0"), FE(4.35, LIN, "opacity", "1"),
		F(4.8, "transform", "translateX(200px)", "opacity", "1"), F(4.85, "opacity", "0"))
	s += fmt.Sprintf(`<circle class="%s" cx="310" cy="348" r="7" fill="%s"/>`, pk, th.Yel)
	out := g(s, cam)

	// STOP slam
	stopBg := b.lf(3.0, 3.85, 0.02, 0.12)
	sh := b.shake(3.05, 0.55, 18)
	word := b.anim(F(3.0, "opacity", "0", "transform", "scale(3)"), F(3.12, "opacity", "1", "transform", "scale(1)"),
		F(3.7, "opacity", "1", "transform", "scale(1.04)"), F(3.85, "opacity", "0", "transform", "scale(.8)"))
	stop := fmt.Sprintf(`<g class="%s"><rect width="%s" height="%s" fill="#000" opacity=".82"/></g>`, stopBg, n(W), n(H)) +
		g(g(text(640, 360, "STOP", 210, th.Pink, 900, "middle", false, `letter-spacing="-6"`)+
			text(640, 440, "JUGGLING PORTS", 64, th.FG, 900, "middle", false, `letter-spacing="2"`), word), sh)
	if th.Name == "hackers" {
		stop += b.glitch(3.0, 0.6, text(640, 360, "STOP", 210, th.Pink, 900, "middle", false, `letter-spacing="-6"`))
	}
	out += stop + b.flash(3.0, 0.6, 0.12, th.Pink)

	// Open loop tease: "don't skip #3".
	tz := b.lf(5.6, 7.0, 0.15, 0.12)
	tease := fmt.Sprintf(`<g class="%s"><rect width="%s" height="%s" fill="%s"/>`, tz, n(W), n(H), th.BG) + b.backdrop(0.45, 160)
	tease += g(text(640, 250, "5 REASONS", 120, th.FG, 900, "middle", false, `letter-spacing="-3"`),
		b.anim(F(5.6, "transform", "scale(1.4)", "opacity", "0"), F(5.8, "transform", "scale(1)", "opacity", "1")))
	tease += g(text(640, 320, "60 SECONDS", 54, th.Teal, 900, "middle", false, `letter-spacing="6"`),
		b.life(5.75, 7.0, L{Fi: 0.15, Enter: "translateY(20px)"}))
	for i, l := range []string{"deploy", "any server", "metrics", "playground", "install"} {
		x := 260 + float64(i)*190
		hot := i == 2
		sw := 1.0
		if hot {
			sw = 2
		}
		tease += g(rect(x-80, 380, 160, 110, ternary(hot, amberFill, th.Card), 14, ternary(hot, th.Amber, th.Border), sw, "")+
			text(x, 432, fmt.Sprintf("#%d", i+1), 34, ternary(hot, th.Amber, th.FG), 900, "middle", false, "")+
			text(x, 466, l, 17, th.Muted, 600, "middle", false, ""),
			b.life(5.85+float64(i)*0.08, 7.0, L{Fi: 0.15, Enter: "translateY(30px)"}))
	}
	arrow := b.anim(F(6.3, "opacity", "0", "transform", "translateY(-10px)"), F(6.45, "opacity", "1", "transform", "translateY(0px)"),
		F(6.6, "transform", "translateY(-8px)"), F(6.75, "transform", "translateY(0px)"), F(6.9, "transform", "translateY(-8px)"))
	tease += g(text(640, 540, "▲ don't skip this one", 22, th.Amber, 800, "middle", false, ""), arrow)
	tease += "</g>"
	return out + tease + b.flash(5.6, 0.3, 0.16, "#fff")
}

func (b *builder) sceneDeploy() string {
	th := b.th
	const t0, t1, a1 = 7.9, 18.0, 12.3
	// A: terminal and config
	sa := g(b.window(60, 96, 540, 180, "zsh", th.Term)+
		b.typed(84, 168, "$ llama-swap --config config.yaml", 8.15, 30, 19, th.FG, th.Term, 500, true)+
		g(text(84, 204, "✓ llama-swap is ready", 17, th.Green, 600, "", true, ""), b.lf(9.35, a1, 0.1, 0))+
		g(text(84, 236, "  6 models · 0 running · ready", 17, th.Muted, 500, "", true, ""), b.lf(9.55, a1, 0.1, 0)),
		b.life(t0, a1, L{Enter: "translateX(-60px)"}))
	cfg := []struct {
		l   string
		c   string
		ind float64
	}{{"models:", th.FG, 0}, {`"qwen3-coder":`, th.Teal, 1}, {"cmd: llama-server --port ${PORT}", th.FG, 2},
		{"     -m qwen3-coder-30b.gguf", th.Muted, 2}, {`"gemma-3":`, th.Teal, 1},
		{"cmd: llama-server --port ${PORT}", th.FG, 2}, {"     -m gemma-3-27b.gguf", th.Muted, 2}, {"ttl: 300", th.Amber, 2}}
	lines := ""
	for i, c := range cfg {
		raw := strings.ReplaceAll(html.EscapeString(c.l), "${PORT}", `<tspan fill="`+th.Amber+`">${PORT}</tspan>`)
		if strings.HasPrefix(c.l, "cmd:") {
			raw = `<tspan fill="` + th.Teal + `">cmd:</tspan>` + raw[4:]
		}
		lines += g(textRaw(668+c.ind*26, 160+float64(i)*30, raw, 17, c.c, 600, "", true, ""),
			b.life(8.6+float64(i)*0.16, a1, L{Fi: 0.12, Enter: "translateX(-20px)"}))
	}
	sa += g(b.window(640, 96, 580, 300, "config.yaml", th.Term)+lines, b.life(8.4, a1, L{Enter: "translateX(60px)"}))
	for i, st := range [][2]string{{"1", "binary"}, {"1", "config file"}, {"0", "dependencies"}} {
		x := 60 + float64(i)*200
		last := i == 2
		sw := 1.0
		if last {
			sw = 2
		}
		sa += g(rect(x, 300, 180, 150, th.Card, 16, ternary(last, th.Teal, th.Border), sw, "")+
			text(x+90, 395, st[0], 92, ternary(last, th.Teal, th.FG), 900, "middle", false, "")+
			text(x+90, 430, st[1], 18, th.Muted, 600, "middle", false, ""),
			b.life(10.2+float64(i)*0.32, a1, L{Fi: 0.16, Enter: "scale(1.8)", Mid: "scale(1)"}))
	}
	out := g(sa, b.punch(t0, a1, 1.03))
	out += b.flash(10.2, 0.18, 0.16, "#fff") + b.flash(10.52, 0.18, 0.16, "#fff") + b.flash(10.84, 0.25, 0.16, "#fff")

	// B: the swap
	const b0 = 12.45
	sb := g(rect(70, 250, 210, 110, th.Card, 16, panelStroke, 1.5, "")+text(175, 300, "Your app", 24, th.FG, 800, "middle", false, "")+
		text(175, 328, "POST /v1/chat", 15, th.Muted, 600, "middle", true, ""), b.life(b0, t1, L{Enter: "translateX(-40px)"}))
	sb += g(rect(450, 250, 260, 110, hubFill, 16, th.Teal, 2.5, "")+text(580, 300, "llama-swap", 28, th.FG, 900, "middle", false, "")+
		text(580, 330, "one endpoint", 16, th.Teal, 700, "middle", true, ""), b.life(b0, t1, L{Enter: "scale(.6)"}))
	sb += g(text(580, 395, "swapping…", 18, th.Amber, 700, "middle", true, ""), b.lf(13.55, 15.2, 0.1, 0))
	sb += g(text(580, 395, "ready ✓", 18, th.Green, 800, "middle", true, ""), b.lf(15.2, t1, 0.1, 0))
	sb += g(`<path d="M280 305H450M710 305H860" stroke="`+panelStroke+`" stroke-width="3" stroke-dasharray="6 6"/>`, b.life(b0, t1, L{}))
	gpu := rect(860, 110, 360, 400, th.Card, 18, panelStroke, 1.5, "") + text(884, 150, "GPU", 22, th.FG, 900, "", false, "") +
		text(1196, 150, "24 GB VRAM", 16, th.Muted, 700, "end", true, "") + rect(884, 170, 312, 316, th.Term, 12, th.Border, 1, "")
	sb += g(gpu, b.life(b0, t1, L{Enter: "translateX(60px)"}))
	qwen := rect(900, 186, 280, 284, hubFill, 10, th.Teal, 2, "") + text(1040, 320, "qwen3-coder", 26, th.FG, 800, "middle", false, "") +
		text(1040, 350, "19.2 GB", 16, th.Teal, 700, "middle", true, "")
	sb += g(qwen, b.life(b0+0.1, 14.3, L{Fi: 0.2, Fo: 0.4, Exit: "translateY(60px) scale(.9)"}))
	gemFill := b.animO("bottom", EASE, F(14.3, "transform", "scaleY(0)"), F(15.2, "transform", "scaleY(1)"))
	sb += g(g(rect(900, 196, 280, 274, "#2a2208", 10, th.Amber, 2, ""), gemFill)+
		text(1040, 320, "gemma-3", 26, th.FG, 800, "middle", false, "")+text(1040, 350, "17.4 GB", 16, th.Amber, 700, "middle", true, ""),
		b.life(14.3, t1, L{Fi: 0.15}))
	sb += g(text(1040, 540, "unloading qwen3-coder…", 16, th.Muted, 600, "middle", true, ""), b.lf(13.7, 14.4, 0.1, 0))
	sb += g(text(1040, 540, "loading gemma-3…", 16, th.Amber, 600, "middle", true, ""), b.lf(14.4, 15.25, 0.1, 0))
	sb += g(text(1040, 540, "gemma-3 READY", 16, th.Green, 800, "middle", true, ""), b.lf(15.25, t1, 0.1, 0))
	req := b.anim(F(12.85, "transform", "translate(0px,0px)", "opacity", "0"), F(12.95, "opacity", "1"),
		F(13.5, "transform", "translate(330px,0px)", "opacity", "1"), F(13.65, "transform", "translate(330px,0px)", "opacity", "0"))
	sb += g(rect(150, 200, 250, 38, amberFill, 19, th.Amber, 1.5, "")+text(275, 225, `"model": "gemma-3"`, 17, th.Amber, 700, "middle", true, ""), req)
	resp := b.anim(F(15.4, "transform", "translate(330px,0px)", "opacity", "0"), F(15.5, "opacity", "1"),
		F(16.1, "transform", "translate(0px,0px)", "opacity", "1"), F(16.3, "opacity", "0"))
	sb += g(rect(150, 380, 250, 38, greenFill, 19, th.Green, 1.5, "")+text(275, 405, "200 OK · streaming", 17, th.Green, 700, "middle", true, ""), resp)
	sb += g(text(300, 495, "Same URL. Different model.", 34, th.FG, 900, "middle", false, ""),
		b.life(16.3, t1, L{Fi: 0.2, Enter: "translateY(30px)"}))
	out += g(sb, b.punch(b0, t1, 1.04))
	return out + b.flash(b0, 0.2, 0.16, "#fff")
}

func (b *builder) sceneServers() string {
	th := b.th
	const t0, t1, a1 = 18.9, 27.0, 24.0
	const cx, cy = 640.0, 295.0
	servers := []string{"llama.cpp", "vLLM", "ik_llama.cpp", "whisper.cpp", "stable-diffusion.cpp", "ComfyUI",
		"audio.cpp", "SGLang", "Docker / Podman", "your server"}
	var lines, chips strings.Builder
	for i, name := range servers {
		ang := -math.Pi/2 + float64(i)*2*math.Pi/float64(len(servers))
		x := cx + math.Cos(ang)*470
		y := cy + math.Sin(ang)*190
		w := math.Max(140, float64(len(name))*11.5+56)
		dx, dy := math.Cos(ang)*500, math.Sin(ang)*400
		tt := 19.0 + float64(i)*0.3
		last := name == "your server"
		chips.WriteString(g(b.chip(x-w/2, y-24, w, 48, name, ternary(last, th.Amber, th.Green), ternary(last, amberFill, th.Card), 18,
			ternary(last, th.Amber, th.Border)),
			b.anim(F(tt, "opacity", "0", "transform", fmt.Sprintf("translate(%.0fpx,%.0fpx) scale(.6)", dx, dy)),
				F(tt+0.35, "opacity", "1", "transform", "translate(0px,0px) scale(1)"),
				F(a1-0.2, "opacity", "1", "transform", "translate(0px,0px) scale(1)"),
				F(a1, "opacity", "0", "transform", "translate(0px,0px) scale(.8)"))))
		draw := b.anim(F(tt+0.3, "stroke-dashoffset", "1"), F(tt+0.55, "stroke-dashoffset", "0"))
		lines.WriteString(g(fmt.Sprintf(`<path class="%s" d="M%s %sL%.0f %.0f" pathLength="1" stroke-dasharray="1" stroke="%s" stroke-width="2"/>`,
			draw, n(cx), n(cy), x, y, th.TealD), b.life(tt, a1, L{Fi: 0.01})))
	}
	s := lines.String()
	var pulse []frame
	for j := 0; j < 30; j++ {
		pulse = append(pulse, FE(19.3+float64(j)*0.15, LIN, "transform", ternary(j%2 != 0, "scale(1.08)", "scale(1)")))
	}
	hub := fmt.Sprintf(`<circle cx="%s" cy="%s" r="88" fill="%s" stroke="%s" stroke-width="3"/>`, n(cx), n(cy), hubFill, th.Teal) +
		text(cx, cy+8, "llama-swap", 26, th.FG, 900, "middle", false, "")
	s += g(g(hub, b.anim(pulse...)), b.life(t0, a1, L{Enter: "scale(.3)"}))
	s += chips.String()
	s += g(rect(330, 530, 620, 60, "#000", 30, th.Teal, 2, "")+
		text(640, 568, "OpenAI API ✓    Anthropic API ✓", 26, th.FG, 900, "middle", false, ""),
		b.life(22.5, a1, L{Fi: 0.15, Enter: "scale(1.6)"}))
	out := g(s, b.punch(t0, a1, 1.05)) + b.flash(22.5, 0.25, 0.16, "#fff")

	eps := []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/embeddings", "/v1/audio/speech",
		"/v1/audio/transcriptions", "/v1/images/generations", "/v1/rerank", "/v1/realtime", "/sdapi/v1/txt2img",
		"/v1/completions", "/infill"}
	sg := ""
	for i, e := range eps {
		x, y := 90+float64(i%3)*375, 110+float64(i/3)*92
		sg += g(rect(x, y, 350, 66, th.Card, 12, th.Border, 1, "")+
			fmt.Sprintf(`<circle cx="%s" cy="%s" r="13" fill="%s" stroke="%s" stroke-width="2"/>`, n(x+30), n(y+33), greenFill, th.Green)+
			text(x+30, y+39, "✓", 16, th.Green, 900, "middle", false, "")+text(x+56, y+40, e, 19, th.FG, 600, "", true, ""),
			b.life(24.05+float64(i)*0.1, t1, L{Fi: 0.15, Enter: "translateY(24px) scale(.95)"}))
	}
	sg += g(text(640, 520, "Upgrade your servers any time.", 40, th.FG, 900, "middle", false, "")+
		text(640, 562, "llama-swap just runs the command you give it.", 22, th.Muted, 600, "middle", false, ""),
		b.life(25.6, t1, L{Fi: 0.2, Enter: "translateY(20px)"}))
	return out + g(sg, b.punch(24.0, t1, 1.03))
}

func (b *builder) sceneRehook() string {
	th := b.th
	const t0, t1 = 27.0, 29.0
	z := b.anim(FE(t0, LIN, "transform", "scale(1)"), F(t1, "transform", "scale(1.18)"))
	s := fmt.Sprintf(`<g class="%s"><rect width="%s" height="%s" fill="#000"/>`, b.lf(t0, t1, 0.1, 0.05), n(W), n(H)) + b.backdrop(0.55, 140)
	s += g(text(640, 300, "But what are your models", 62, th.FG, 900, "middle", false, `letter-spacing="-1.5"`)+
		g(text(640, 400, "actually doing?", 96, th.Amber, 900, "middle", false, `letter-spacing="-3"`),
			b.life(27.45, t1, L{Fi: 0.12, Enter: "scale(1.5)"})), z)
	s += "</g>"
	return s + b.flash(27.45, 0.3, 0.1, th.Amber)
}

func (b *builder) sceneMetrics() string {
	th := b.th
	const t0, t1, a1, b1 = 29.9, 40.0, 34.2, 36.9
	const X, Y, Wd, Hd = 40.0, 56.0, 1200.0, 540.0
	base := b.uiFrame(X, Y, Wd, Hd, "Activity", "Activity")
	mx := X + 220

	// A: graphs
	sa := ""
	cards := []struct {
		lbl  string
		vals []string
		col  string
		sub  string
	}{
		{"Requests", []string{"0", "212", "684", "1,047", "1,284"}, th.Blue, "0 HTTP errors"},
		{"Input tokens", []string{"0", "1.9M", "4.7M", "7.2M", "8.6M"}, th.Blue, "includes cached"},
		{"Cached tokens", []string{"0", "0.8M", "2.3M", "3.5M", "4.2M"}, th.Teal, "reused from cache"},
		{"Output tokens", []string{"0", "0.4M", "1.1M", "1.6M", "1.9M"}, th.Amber, "generated"},
	}
	for i, c := range cards {
		x, y := mx+float64(i)*242, Y+70
		sa += g(rect(x, y, 228, 104, th.Card, 12, th.Border, 1, "")+
			fmt.Sprintf(`<circle cx="%s" cy="%s" r="4.5" fill="%s"/>`, n(x+20), n(y+26), c.col)+
			text(x+32, y+31, c.lbl, 15, th.Muted, 600, "", false, "")+text(x+18, y+90, c.sub, 13, dimText, 500, "", false, "")+
			b.counter(x+18, y+68, c.vals, 30.15+float64(i)*0.05, 0.22, 32, th.FG, 850, "", T),
			b.life(30.0+float64(i)*0.07, a1, L{Fi: 0.2, Enter: "translateY(20px)"}))
	}
	cxx, cyy := mx, Y+194
	chart := rect(cxx, cyy, 600, 320, th.Card, 12, th.Border, 1, "") + text(cxx+20, cyy+34, "Token usage", 19, th.FG, 800, "", false, "")
	chart += text(cxx+20, cyy+58, "tokens per hour", 14, th.Muted, 500, "", false, "")
	for j, v := range [][3]float64{{30, 20, 10}, {50, 40, 14}, {20, 60, 22}, {70, 50, 18}, {40, 90, 30}, {90, 70, 26},
		{60, 110, 34}, {80, 80, 20}, {100, 120, 40}, {70, 140, 36}, {120, 100, 44}, {90, 150, 50}} {
		u, c, o := v[0], v[1], v[2]
		bx := cxx + 34 + float64(j)*46
		by := cyy + 296
		grow := b.animO("bottom", EASE, F(30.4+float64(j)*0.06, "transform", "scaleY(0)"), F(31.0+float64(j)*0.06, "transform", "scaleY(1)"))
		bars := fmt.Sprintf(`<rect x="%s" y="%s" width="30" height="%s" fill="%s"/>`, n(bx), n(by-u), n(u), th.Blue) +
			fmt.Sprintf(`<rect x="%s" y="%s" width="30" height="%s" fill="%s"/>`, n(bx), n(by-u-c), n(c), th.Teal) +
			fmt.Sprintf(`<rect x="%s" y="%s" width="30" height="%s" rx="3" fill="%s"/>`, n(bx), n(by-u-c-o), n(o), th.Amber)
		chart += g(bars, grow)
	}
	sa += g(chart, b.life(30.1, a1, L{Fi: 0.2, Enter: "translateY(30px)"}))
	dx0, dy0 := mx+616, Y+194
	don := rect(dx0, dy0, 352, 320, th.Card, 12, th.Border, 1, "") + text(dx0+20, dy0+34, "Model usage", 19, th.FG, 800, "", false, "")
	segs := []struct {
		f             float64
		col, name, pc string
	}{{0.58, th.Blue, "qwen3-coder", "58%"}, {0.23, th.Amber, "gpt-oss-120b", "23%"},
		{0.15, th.Teal, "gemma-3-27b", "15%"}, {0.04, "#a78bfa", "llama-3.1-8b", "4%"}}
	acc := 0.0
	ccx, ccy := dx0+100, dy0+180
	for k, sg := range segs {
		fk := float64(k)
		draw := b.anim(F(30.6+fk*0.25, "stroke-dashoffset", n(sg.f)), F(31.0+fk*0.25, "stroke-dashoffset", "0"))
		don += fmt.Sprintf(`<g transform="rotate(%.1f %s %s)"><circle class="%s" cx="%s" cy="%s" r="64" fill="none" stroke="%s" `+
			`stroke-width="22" pathLength="1" stroke-dasharray="%.3f 1"/></g>`, -90+acc*360, n(ccx), n(ccy), draw, n(ccx), n(ccy), sg.col, sg.f-0.006)
		acc += sg.f
		ly := dy0 + 112 + fk*44
		don += g(fmt.Sprintf(`<rect x="%s" y="%s" width="10" height="10" rx="2" fill="%s"/>`, n(dx0+196), n(ly-11), sg.col)+
			text(dx0+212, ly, sg.name, 13, th.FG, 600, "", false, "")+text(dx0+334, ly, sg.pc, 13, th.Muted, 600, "end", false, ""),
			b.life(30.7+fk*0.25, a1, L{Fi: 0.15}))
	}
	don += b.counter(ccx, ccy+8, []string{"0", "4.1M", "8.3M", "10.5M"}, 30.6, 0.3, 22, th.FG, 850, "middle", T)
	sa += g(don, b.life(30.2, a1, L{Fi: 0.2, Enter: "translateY(30px)"}))

	// B: live request table
	type col struct {
		name string
		ox   float64
	}
	cols := []col{{"ID", 0}, {"Time", 50}, {"Model", 140}, {"Status", 330}, {"Cached", 410}, {"Prompt", 500},
		{"Generated", 590}, {"Decode", 700}, {"Duration", 810}}
	ty := Y + 80
	sb := rect(mx, ty-10, 960, 440, th.Card, 12, th.Border, 1, "")
	for _, c := range cols {
		sb += text(mx+20+c.ox, ty+22, c.name, 14, th.Muted, 700, "", false, "")
	}
	sb += fmt.Sprintf(`<path d="M%s %sH%s" stroke="%s"/>`, n(mx), n(ty+38), n(mx+960), th.Border)
	rows := [][]string{
		{"1284", "now", "gpt-oss-120b", "200", "300", "900", "300", "60.0 t/s", "5.55s"},
		{"1283", "4s", "qwen3-coder-30b", "200", "1,200", "1,800", "220", "90.0 t/s", "5.00s"},
		{"1282", "9s", "gemma-3-27b", "200", "-", "600", "180", "45.0 t/s", "6.55s"},
		{"1281", "12s", "llama-3.1-8b", "200", "-", "100", "120", "140.0 t/s", "1.16s"},
		{"1280", "20s", "whisper-large-v3", "200", "-", "-", "-", "-", "2.10s"},
		{"1279", "31s", "qwen3-coder-30b", "200", "1,200", "1,800", "220", "90.0 t/s", "5.00s"},
		{"1278", "44s", "gpt-oss-120b", "200", "300", "900", "300", "60.0 t/s", "5.55s"},
	}
	for ri, row := range rows {
		ry := ty + 76 + float64(ri)*52
		cells := ""
		for ci, c := range cols {
			color := th.FG
			weight := 500
			switch c.name {
			case "Model":
				color, weight = th.Teal, 600
			case "Status":
				color = th.Green
			}
			cells += text(mx+20+c.ox, ry, row[ci], 15, color, weight, "", false, "")
		}
		cells += fmt.Sprintf(`<path d="M%s %sH%s" stroke="#2a2040"/>`, n(mx+10), n(ry+20), n(mx+950))
		appear := 35.2 // the newest row lands last
		if ri > 0 {
			appear = 34.35 + float64(len(rows)-1-ri)*0.07
		}
		sb += g(cells, b.life(appear, b1+0.6, L{Fi: 0.2, Enter: "translateY(-24px)"}))
	}
	sb += fmt.Sprintf(`<rect class="%s" x="%s" y="%s" width="948" height="40" rx="8" fill="%s" fill-opacity=".12" stroke="%s" stroke-width="2"/>`,
		b.life(35.9, b1+0.6, L{Fi: 0.15}), n(mx+6), n(ty+50), th.Teal, th.Teal)
	cur := b.anim(F(35.4, "transform", "translate(160px,260px)", "opacity", "0"), F(35.5, "opacity", "1"),
		F(36.2, "transform", "translate(0px,0px)", "opacity", "1"), F(36.45, "transform", "translate(0px,0px) scale(.85)"),
		F(36.6, "transform", "translate(0px,0px) scale(1)"), F(b1, "opacity", "1"), F(b1+0.2, "opacity", "0"))
	sb += gAt(`<path class="`+cur+`" d="M0 0L0 26L7 19L12 31L17 29L12 17L22 17Z" fill="#fff" stroke="#000" stroke-width="1.5"/>`, "", mx+380, ty+70)
	ripple := b.anim(F(36.45, "transform", "scale(.2)", "opacity", ".9"), F(36.9, "transform", "scale(2.4)", "opacity", "0"))
	sb += fmt.Sprintf(`<circle class="%s" cx="%s" cy="%s" r="16" fill="none" stroke="%s" stroke-width="3"/>`, ripple, n(mx+380), n(ty+70), th.Teal)

	// C: capture dialog
	sc := fmt.Sprintf(`<rect x="%s" y="%s" width="%s" height="%s" rx="14" fill="#000" opacity=".6"/>`, n(X), n(Y), n(Wd), n(Hd))
	const dx, dy, dw, dh = 140.0, 92.0, 1000.0, 470.0
	sc += rect(dx, dy, dw, dh, paneFill, 16, panelStroke, 1.5, "")
	sc += text(dx+26, dy+40, "Capture #1284", 22, th.FG, 900, "", false, "") +
		text(dx+196, dy+40, "gpt-oss-120b · 200 · 5.55s", 16, th.Muted, 600, "", true, "")
	for k, tab := range []string{"Summary", "Request", "Response"} {
		on := k > 0
		tx := dx + 26 + float64(k)*120
		sc += rect(tx, dy+58, 108, 32, ternary(on, "#2a1d40", "none"), 8, ternary(on, th.Teal, ""), 1.2, "") +
			text(tx+54, dy+80, tab, 15, ternary(on, th.FG, th.Muted), 700, "middle", false, "")
	}
	sc += rect(dx+26, dy+108, 460, 336, th.Term, 10, th.Border, 1, "") + rect(dx+514, dy+108, 460, 336, th.Term, 10, th.Border, 1, "")
	req := []string{"POST /v1/chat/completions", "{", `  "model": "gpt-oss-120b",`, `  "stream": true,`, `  "messages": [{`,
		`    "role": "user",`, `    "content": "Why put one`, `      proxy in front of…"`, "  }]", "}"}
	for k, l := range req {
		color := th.FG
		if k == 0 {
			color = th.Amber
		} else if strings.Contains(l, `"`) && strings.Contains(l, ":") {
			color = th.Teal
		}
		sc += g(text(dx+44, dy+140+float64(k)*29, l, 15, color, 600, "", true, ""), b.lf(37.2+float64(k)*0.08, t1, 0.08, 0))
	}
	res := []string{"HTTP/1.1 200 OK", "content-type: text/event-stream", "", `data: {"delta":"Because"}`, `data: {"delta":" your"}`,
		`data: {"delta":" apps"}`, `data: {"delta":" only…"}`, "", `data: {"usage":{"total":1200}}`, "data: [DONE]"}
	for k, l := range res {
		color := th.FG
		switch {
		case k == 0:
			color = th.Green
		case k == 1:
			color = th.Muted
		case strings.Contains(l, "usage"):
			color = th.Amber
		}
		sc += g(text(dx+532, dy+140+float64(k)*29, l, 15, color, 600, "", true, ""), b.lf(37.6+float64(k)*0.1, t1, 0.08, 0))
	}
	sticker := b.anim(F(38.4, "opacity", "0", "transform", "rotate(-8deg) scale(2.2)"), F(38.6, "opacity", "1", "transform", "rotate(-8deg) scale(1)"))
	sc += g(rect(1010, 60, 220, 62, th.Amber, 12, "", 0, "")+text(1120, 101, "told you. #3", 28, amberFill, 900, "middle", false, ""), sticker)
	pop := b.life(b1, t1, L{Fi: 0.22, Enter: "scale(.85) translateY(40px)"})
	body := base + g(sa, b.lf(29.95, a1, 0.15, 0)) + g(sb, b.lf(a1, t1, 0.2, 0)) + g(sc, pop)
	out := g(g(body, b.punch(t0, t1, 1.03)), b.life(t0, t1, L{Fi: 0.25, Enter: "scale(.92)"}))
	return out + b.flash(a1, 0.18, 0.16, "#fff") + b.flash(b1, 0.2, 0.16, "#fff")
}

func (b *builder) scenePlayground() string {
	th := b.th
	const t0, t1 = 40.9, 50.0
	const X, Y, Wd, Hd = 40.0, 56.0, 1200.0, 540.0
	s := b.uiFrame(X, Y, Wd, Hd, "Playground", "Playground / Chat")
	mx := X + 220
	const tw = 136.0
	for i, tb := range []string{"Chat", "Images", "Speech", "Transcription", "Realtime", "Rerank", "Load Test"} {
		s += text(mx+20+float64(i)*tw+tw/2, Y+86, tb, 15, ternary(i == 0, th.FG, th.Muted), 600, "middle", false, "")
	}
	// The underline hops across the tabs while their names flash up.
	uf := []frame{F(t0, "transform", "translateX(0px)")}
	for i := 1; i < 7; i++ {
		tt := 46.9 + float64(i-1)*0.45
		uf = append(uf, F(tt, "transform", "translateX("+px(float64(i-1)*tw)+")"), F(tt+0.2, "transform", "translateX("+px(float64(i)*tw)+")"))
	}
	s += fmt.Sprintf(`<rect class="%s" x="%s" y="%s" width="%s" height="3" rx="1.5" fill="%s"/>`, b.anim(uf...), n(mx+30), n(Y+96), n(tw-20), th.Teal)
	s += rect(mx+16, Y+112, 900, 40, th.Card, 8, th.Border, 1, "")
	s += g(text(mx+32, Y+138, "Select a model…", 16, dimText, 500, "", false, ""), b.lf(t0, 41.3, 0.01, 0.01))
	s += b.typed(mx+32, Y+138, "gpt-oss-120b", 41.3, 22, 16, th.FG, th.Card, 600, false)
	s += rect(mx+928, Y+112, 40, 40, th.Card, 8, th.Border, 1, "") + text(mx+948, Y+138, "⚙", 18, th.Muted, 500, "middle", false, "")
	s += g(rect(mx+460, Y+172, 500, 42, "#1f9ea8", 21, "", 0, "")+
		text(mx+710, Y+199, "Why put one proxy in front of all my local models?", 16, darkInk, 700, "middle", false, ""),
		b.life(42.0, T, L{Fi: 0.2, Enter: "translateY(20px) scale(.9)"}))
	s += g(text(mx+950, Y+236, "900 tokens · 300 cached · 300ms", 13, th.Muted, 500, "end", false, ""), b.lf(42.3, T, 0.2, 0))
	reply := []string{"Because your apps only ever need one URL.",
		"llama-swap starts the right server on demand,",
		"unloads the old one to free up your VRAM,",
		"and logs every token so you can see what happened."}
	for k, l := range reply {
		s += b.typed(mx+40, Y+280+float64(k)*34, l, 42.7+float64(k)*0.85, float64(len(l))/0.82, 19, th.FG, th.BG, 500, false)
	}
	car := []frame{FE(42.7, "steps(1,end)", "opacity", "1")}
	for j := 1; j < 16; j++ {
		car = append(car, FE(42.7+float64(j)*0.25, "steps(1,end)", "opacity", fmt.Sprint((j+1)%2)))
	}
	car = append(car, F(46.3, "opacity", "0"))
	s += fmt.Sprintf(`<rect class="%s" x="%s" y="%s" width="10" height="20" fill="%s"/>`, b.anim(car...), n(mx+40), n(Y+400), th.Teal)
	s += g(text(mx+40, Y+432, "› 300 tokens · 5.0s · 60.00 t/s", 14, th.Muted, 600, "", false, ""), b.lf(46.2, T, 0.2, 0))
	s += g(rect(mx+620, Y+380, 280, 70, greenFill, 14, th.Green, 2, "")+text(mx+760, Y+427, "60 tok/s", 34, th.Green, 900, "middle", false, ""),
		b.life(46.2, 47.0, L{Fi: 0.15, Enter: "scale(1.6)", Mid: "scale(1)", Exit: "scale(.9)"}))
	s += rect(mx+140, Y+470, 680, 50, th.Card, 25, th.Border, 1, "") + text(mx+176, Y+501, "Type a message…", 15, dimText, 500, "", false, "")
	s += fmt.Sprintf(`<circle cx="%s" cy="%s" r="17" fill="%s"/>`, n(mx+795), n(Y+495), th.TealD) + text(mx+795, Y+501, "↑", 18, darkInk, 900, "middle", false, "")
	words := [][2]string{{"Images", "flux · stable-diffusion.cpp"}, {"Speech", "text → audio"}, {"Transcription", "whisper.cpp"},
		{"Realtime", "voice, websockets"}, {"Rerank", "search quality"}, {"Load Test", "how fast is it?"}}
	ov := ""
	for i, w := range words {
		tt := 46.95 + float64(i)*0.45
		end := tt + 0.45
		if i == len(words)-1 {
			end = t1
		}
		ov += g(rect(mx+230, Y+230, 500, 150, th.Term, 20, th.Teal, 2, "")+text(mx+480, Y+312, w[0], 56, th.FG, 900, "middle", false, "")+
			text(mx+480, Y+350, w[1], 18, th.Teal, 700, "middle", true, ""),
			b.life(tt, end, L{Fi: 0.08, Fo: 0.04, Enter: "scale(1.25)", Exit: "scale(.92)"}))
	}
	s += fmt.Sprintf(`<rect class="%s" x="%s" y="%s" width="%s" height="%s" fill="#000" opacity=".55"/>`,
		b.lf(46.95, t1, 0.1, 0), n(X+200), n(Y+110), n(Wd-200), n(Hd-110)) + ov
	return g(g(s, b.punch(t0, t1, 1.03)), b.life(t0, t1, L{Fi: 0.25, Enter: "scale(.92)"}))
}

func (b *builder) sceneInstall() string {
	th := b.th
	const t0, t1 = 50.9, 56.0
	s := g(text(640, 130, "Pick your favorite.", 54, th.FG, 900, "middle", false, `letter-spacing="-1.5"`),
		b.life(t0, t1, L{Fi: 0.2, Enter: "translateY(-20px)"}))
	opts := [][2]string{{"Homebrew", "macOS · Linux"}, {"WinGet", "Windows"}, {"Docker", "CUDA · Vulkan"},
		{"MacPorts", "macOS"}, {"Binaries", "every release"}, {"Source", "go build"}}
	cols := []string{th.Pink, th.Teal, th.Amber, th.Teal, th.Amber, th.Pink}
	for i, o := range opts {
		x, y := 160+float64(i%3)*330, 180+float64(i/3)*170
		s += g(rect(x, y, 300, 140, "none", 18, cols[i], 9, `stroke-opacity=".2"`)+rect(x, y, 300, 140, paneFill, 18, cols[i], 2.5, "")+
			text(x+150, y+76, o[0], 40, th.FG, 900, "middle", false, "")+
			text(x+150, y+110, o[1], 17, cols[i], 700, "middle", true, ""),
			b.life(51.1+float64(i)*0.28, t1, L{Fi: 0.2, Enter: "scale(1.5)", Mid: "scale(1)"}))
	}
	s += g(text(640, 560, "one binary, one config file, done", 22, th.Muted, 600, "middle", true, ""), b.lf(53.2, t1, 0.2, 0))
	out := g(g(s, b.punch(t0, t1, 1.04)), b.life(t0, t1, L{Fi: 0.2, Enter: "scale(.92)"}))
	for i := 0; i < 6; i++ {
		out += b.flash(51.1+float64(i)*0.28, 0.12, 0.16, "#fff")
	}

	// End card, then a fade to the first frame so the loop is seamless.
	const e0 = 56.0
	ec := b.backdrop(1, 60)
	ec += g(text(640, 250, "llama-swap", 128, "url(#logo)", 900, "middle", false, `letter-spacing="-5"`),
		b.anim(F(e0, "opacity", "0", "transform", "scale(1.5)"), F(e0+0.25, "opacity", "1", "transform", "scale(1)")))
	ec += g(text(640, 312, "Every local model. One endpoint.", 34, th.FG, 800, "middle", false, `stroke="#0d0817" stroke-width="8" paint-order="stroke"`),
		b.life(e0+0.3, T, L{Fi: 0.25, Enter: "translateY(20px)"}))
	for i, p := range []string{"1 binary", "1 config", "0 dependencies", "any server"} {
		x := 280 + float64(i)*180
		ec += g(rect(x, 350, 160, 44, th.Card, 22, th.Border, 1, "")+text(x+80, 378, p, 17, th.Muted, 700, "middle", false, ""),
			b.life(e0+0.5+float64(i)*0.1, T, L{Fi: 0.2, Enter: "translateY(16px)"}))
	}
	pul := []frame{F(e0+0.9, "opacity", "0", "transform", "scale(.7)"), F(e0+1.15, "opacity", "1", "transform", "scale(1)")}
	for j := 0; j < 5; j++ {
		pul = append(pul, FE(e0+1.6+float64(j)*0.5, "ease-in-out", "opacity", "1", "transform", ternary(j%2 == 0, "scale(1.06)", "scale(1)")))
	}
	ec += g(rect(440, 430, 400, 76, "url(#btn)", 38, "", 0, "")+text(640, 478, "Install llama-swap  →", 30, darkInk, 900, "middle", false, ""), b.anim(pul...))
	ec += g(text(640, 548, "github.com/mostlygeek/llama-swap", 20, th.Muted, 600, "middle", true, ""), b.lf(e0+1.3, T, 0.3, 0))
	endfade := b.anim(FE(59.55, LIN, "opacity", "0"), F(60, "opacity", "1"))
	out += g(ec, b.life(e0, T, L{Fi: 0.2})) + b.flash(e0, 0.4, 0.16, "#fff")
	out += fmt.Sprintf(`<rect class="%s" width="%s" height="%s" fill="%s"/>`, endfade, n(W), n(H), th.BG)
	return out
}

// overlays are the captions, chapter badge and progress bar on top of
// every scene.
func (b *builder) overlays() string {
	th := b.th
	var s strings.Builder
	for _, c := range captions {
		a := b.anim(F(c.t0-0.001, "opacity", "0", "transform", "scale(.8)"), F(c.t0, "opacity", "0", "transform", "scale(.8)"),
			F(c.t0+0.12, "opacity", "1", "transform", "scale(1.04)"), F(c.t0+0.2, "opacity", "1", "transform", "scale(1)"),
			F(c.t1-0.06, "opacity", "1", "transform", "scale(1)"), F(c.t1, "opacity", "0", "transform", "scale(1)"))
		s.WriteString(g(`<text x="640" y="662" font-size="44" font-weight="900" text-anchor="middle" fill="#fff" `+
			`stroke="#000" stroke-width="10" stroke-linejoin="round" paint-order="stroke" letter-spacing="-.5">`+rich(c.s, th.Yel)+`</text>`, a))
	}
	for i, c := range chapters {
		end := 56.0
		if i < len(chapters)-1 {
			end = chapters[i+1].t
		}
		w := float64(len(c.title))*10.5 + 76
		s.WriteString(g(rect(20, 14, w, 34, "#000", 17, th.Teal, 1.5, "")+text(38, 37, fmt.Sprintf("#%d", i+1), 16, th.Teal, 900, "", false, "")+
			text(70, 37, c.title, 15, th.FG, 800, "", false, `letter-spacing="1"`),
			b.life(c.t+0.9, end, L{Fi: 0.2, Fo: 0.1, Enter: "translateX(-30px)"})))
	}
	bar := b.animO("left", EASE, FE(0, LIN, "transform", "scaleX(0)"), F(T, "transform", "scaleX(1)"))
	fmt.Fprintf(&s, `<rect x="0" y="%s" width="%s" height="6" fill="#27272a"/>`, n(H-6), n(W))
	fmt.Fprintf(&s, `<rect class="%s" x="0" y="%s" width="%s" height="6" fill="%s"/>`, bar, n(H-6), n(W), th.Pink)
	for _, c := range chapters {
		lit := b.anim(FE(c.t-0.01, LIN, "fill", "#5a4d75"), F(c.t, "fill", "#fff"))
		fmt.Fprintf(&s, `<rect class="%s" x="%.1f" y="%s" width="4" height="10" fill="#5a4d75"/>`, lit, c.t/T*W-2, n(H-10))
	}
	return s.String()
}
