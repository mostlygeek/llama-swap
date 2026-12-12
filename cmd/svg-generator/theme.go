package main

import (
	"fmt"
	"strings"
)

type theme struct {
	Name                                string
	BG, Card, Border, FG, Muted         string
	Teal, TealD, Amber, Blue, Green     string
	Red, Pink, Yel, Term                string
	Font                                string
	SkyMid, SkyLow, HorizonGlow, ScanOp string
}

var themes = map[string]theme{
	// Laserwave: synthwave sunset, neon grid.
	"laser": {
		Name: "laser",
		BG:   "#0d0817", Card: "#1a1228", Border: "#3a2c55", FG: "#fafafa", Muted: "#b9a8d6",
		Teal: "#40e0ff", TealD: "#2a9fd6", Amber: "#ffe261", Blue: "#9d7cff", Green: "#74dfc4",
		Red: "#ff3864", Pink: "#ff4fd8", Yel: "#ffe261", Term: "#120c1e",
		Font:   "Inter,'Segoe UI',system-ui,-apple-system,sans-serif",
		SkyMid: "#2a0d4a", SkyLow: "#12061f", HorizonGlow: "#2a0d4a", ScanOp: ".18",
	},
	// Hackers: green phosphor, wireframe data city and an analog CRT.
	"hackers": {
		Name: "hackers",
		BG:   "#020805", Card: "#04120b", Border: "#0f5a38", FG: "#dcffe9", Muted: "#5fd39a",
		Teal: "#00ff9c", TealD: "#00b36e", Amber: "#ff9e1b", Blue: "#00e5ff", Green: "#39ff14",
		Red: "#ff2a2a", Pink: "#ff4fd8", Yel: "#ffe261", Term: "#120c1e",
		Font:   "ui-monospace,'JetBrains Mono',SFMono-Regular,Menlo,Consolas,monospace",
		SkyMid: "#031a10", SkyLow: "#010604", HorizonGlow: "#03301c", ScanOp: ".3",
	},
}

func (b *builder) gridFloorCSS() {
	for k := 0; k < 9; k++ {
		y0 := HZ + (H-HZ)*sq(float64(k)/9)
		y1 := HZ + (H-HZ)*sq(float64(k+1)/9)
		b.addCSS(fmt.Sprintf("gl%d", k), fmt.Sprintf(
			"@keyframes gl%d{from{transform:translateY(0)}to{transform:translateY(%.1fpx)}}.gl%d{animation:gl%d .9s linear infinite}",
			k, y1-y0, k, k))
	}
}

func sq(v float64) float64 { return v * v }

func gridLines(spacing float64, count int) string {
	var s strings.Builder
	for k := -count; k <= count; k++ {
		fmt.Fprintf(&s, `<path d="M640 %sL%s %s"/>`, n(HZ), n(640+float64(k)*spacing), n(H))
	}
	for k := 0; k < 9; k++ {
		fmt.Fprintf(&s, `<path class="gl%d" d="M0 %.1fH%s"/>`, k, HZ+(H-HZ)*sq(float64(k)/9), n(W))
	}
	return s.String()
}

// backdrop draws the theme's scenery at the given opacity. sunY lowers the
// laser sun below the horizon for quieter scenes.
func (b *builder) backdrop(alpha, sunY float64) string {
	th := b.th
	if th.Name == "hackers" {
		return fmt.Sprintf(`<g opacity="%s"><use href="#hbg"/></g>`, n(alpha))
	}
	b.gridFloorCSS()
	lines := gridLines(150, 12)
	return fmt.Sprintf(`<g opacity="%s"><rect width="%s" height="%s" fill="url(#sky)"/>`, n(alpha), n(W), n(H)) +
		fmt.Sprintf(`<g transform="translate(0 %s)"><circle cx="640" cy="%s" r="190" fill="url(#sunglow)"/>`+
			`<circle cx="640" cy="%s" r="135" fill="url(#sun)" mask="url(#sunstripes)"/></g>`, n(sunY), n(HZ), n(HZ)) +
		fmt.Sprintf(`<rect y="%s" width="%s" height="%s" fill="#12061f"/>`, n(HZ), n(W), n(H-HZ)) +
		fmt.Sprintf(`<g fill="none" clip-path="url(#floor)"><g stroke="%s" stroke-width="7" opacity=".16">%s</g>`+
			`<g stroke="%s" stroke-width="2" opacity=".8">%s</g></g>`, th.Pink, lines, th.Pink, lines) +
		fmt.Sprintf(`<rect y="%s" width="%s" height="4" fill="%s" opacity=".9"/>`, n(HZ-2), n(W), th.Pink) +
		fmt.Sprintf(`<rect y="%s" width="%s" height="90" fill="url(#horizonfade)"/></g>`, n(HZ), n(W))
}

// hackersCity is the wireframe skyline over a scrolling grid. It is defined
// once in <defs> and reused, since it is the most expensive part to draw.
func (b *builder) hackersCity() string {
	th := b.th
	rnd := newPyRand(7)
	var city strings.Builder
	cols := []string{th.Teal, th.Teal, th.Blue, th.Pink}
	ops := []string{".35", ".6", ".9"}
	for x := -20; float64(x) < W; {
		w := rnd.intn(46, 96)
		h := rnd.intn(70, 250)
		if abs(float64(x)+float64(w)/2-640) < 260 && rnd.float() < .5 {
			h += 120
		}
		y := int(HZ) - h
		col := cols[rnd.below(4)]
		fmt.Fprintf(&city, `<rect x="%d" y="%d" width="%d" height="%d" fill="#010a06" stroke="%s" stroke-width="1.3" stroke-opacity=".8"/>`,
			x, y, w, h, col)
		fmt.Fprintf(&city, `<path d="M%d %dl12 -9V%s" fill="none" stroke="%s" stroke-opacity=".45"/>`, x+w, y, n(HZ), col)
		for wy := y + 12; wy < int(HZ)-8; wy += 16 {
			for wx := x + 8; wx < x+w-8; wx += 12 {
				if rnd.float() < .22 {
					fmt.Fprintf(&city, `<rect x="%d" y="%d" width="5" height="7" fill="%s" opacity="%s"/>`, wx, wy, col, ops[rnd.below(3)])
				}
			}
		}
		x += w + rnd.intn(4, 18)
	}
	b.gridFloorCSS()
	return fmt.Sprintf(`<g id="hbg"><rect width="%s" height="%s" fill="url(#sky)"/>%s`, n(W), n(H), city.String()) +
		fmt.Sprintf(`<rect y="%s" width="%s" height="%s" fill="#010604"/>`, n(HZ), n(W), n(H-HZ)) +
		fmt.Sprintf(`<g stroke="%s" stroke-width="1.5" fill="none" opacity=".6" clip-path="url(#floor)">%s</g>`, th.Teal, gridLines(130, 14)) +
		fmt.Sprintf(`<rect y="%s" width="%s" height="2" fill="%s"/>`, n(HZ-1), n(W), th.Teal) +
		fmt.Sprintf(`<rect y="%s" width="%s" height="90" fill="url(#horizonfade)"/></g>`, n(HZ), n(W))
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// hexRain draws falling hex columns once, behind everything. Drawing it in
// every scene's backdrop made playback choppy.
func (b *builder) hexRain() string {
	rnd := newPyRand(11)
	const digits = "0123456789ABCDEF"
	pers := []float64{4, 5, 6, 7.5}
	ops := []string{"0.1", "0.16", "0.22"}
	var s strings.Builder
	for c := 0; c < 12; c++ {
		x := 30 + c*106 + rnd.intn(-10, 10)
		var rows strings.Builder
		for r := 0; r < 34; r++ {
			fmt.Fprintf(&rows, `<tspan x="%d" dy="22">%c%c</tspan>`, x, digits[rnd.below(16)], digits[rnd.below(16)])
		}
		per := pers[rnd.below(4)]
		name := fmt.Sprintf("hr%d", c)
		b.addCSS(name, fmt.Sprintf("@keyframes %s{from{transform:translateY(-748px)}to{transform:translateY(0)}}"+
			".%s{animation:%s %ss linear infinite;animation-delay:-%.2fs}", name, name, name, n(per), rnd.float()*per))
		fmt.Fprintf(&s, `<text class="%s" y="0" font-size="15" fill="%s" opacity="%s" `+
			`font-family="ui-monospace,Menlo,Consolas,monospace">%s%s</text>`, name, b.th.Teal, ops[rnd.below(3)], rows.String(), rows.String())
	}
	return s.String()
}

// hud draws corner brackets and a vignette.
func (b *builder) hud() string {
	var s strings.Builder
	for _, c := range [][4]float64{{14, 60, 1, 1}, {W - 14, 60, -1, 1}, {14, H - 20, 1, -1}, {W - 14, H - 20, -1, -1}} {
		x, y, dx, dy := c[0], c[1], c[2], c[3]
		fmt.Fprintf(&s, `<path d="M%s %sV%sH%s" fill="none" stroke="%s" stroke-width="2" opacity=".7"/>`,
			n(x), n(y+dy*26), n(y), n(x+dx*26), b.th.Teal)
	}
	fmt.Fprintf(&s, `<rect width="%s" height="%s" fill="url(#vignette)" pointer-events="none"/>`, n(W), n(H))
	return s.String()
}

// crt is the analog layer: RGB grille, rolling hum bar, VHS counter and a
// curved glass bezel.
func (b *builder) crt() string {
	th := b.th
	b.addCSS("hum", "@keyframes hum{from{transform:translateY(-200px)}to{transform:translateY(760px)}}.hum{animation:hum 7s linear infinite}")
	s := fmt.Sprintf(`<rect width="%s" height="%s" fill="url(#grille)" opacity=".07" pointer-events="none"/>`, n(W), n(H))
	s += fmt.Sprintf(`<rect class="hum" width="%s" height="160" fill="url(#hum)" pointer-events="none"/>`, n(W))
	var bl []frame
	for i := 0; i <= 100; i++ {
		bl = append(bl, FE(float64(i)*0.6, "steps(1,end)", "opacity", fmt.Sprint((i+1)%2)))
	}
	s += g(text(W-236, 40, "▶ PLAY", 18, th.FG, 800, "end", false, ""), b.anim(bl...))
	tc := make([]string, int(Play))
	for i := range tc {
		tc[i] = fmt.Sprintf("SP 00:%02d:%02d", i/60, i%60)
	}
	s += b.counter(W-40, 40, tc, 0, T/Play, 18, th.FG, 700, "end", T)
	glass := fmt.Sprintf("M48 8H%sQ%s 10 %s 48V%sQ%s %s %s %sH48Q6 %s 8 %sV48Q6 10 48 8Z",
		n(W-48), n(W-6), n(W-8), n(H-48), n(W-6), n(H-6), n(W-48), n(H-8), n(H-6), n(H-48))
	s += fmt.Sprintf(`<path fill-rule="evenodd" fill="#000" pointer-events="none" d="M-5 -5H%sV%sH-5Z %s"/>`, n(W+5), n(H+5), glass)
	s += fmt.Sprintf(`<path fill="none" stroke="#fff" stroke-opacity=".06" stroke-width="3" pointer-events="none" d="%s"/>`, glass)
	return s
}

func (b *builder) defs(city string) string {
	th := b.th
	var stripes strings.Builder
	for i := 0; i < 6; i++ {
		fi := float64(i)
		fmt.Fprintf(&stripes, `<rect y="%.0f" width="%s" height="%.0f" fill="#000"/>`, HZ-70+fi*16+fi*fi*0.6, n(W), 2+fi*1.6)
	}
	logo := [3]string{th.Pink, "#f4e9ff", th.Teal}
	if th.Name == "hackers" {
		logo = [3]string{th.Teal, th.Blue, th.Pink}
	}
	return "<defs>" +
		fmt.Sprintf(`<linearGradient id="sky" x2="0" y2="1"><stop offset="0" stop-color="%s"/><stop offset=".63" stop-color="%s"/><stop offset="1" stop-color="%s"/></linearGradient>`, th.BG, th.SkyMid, th.SkyLow) +
		fmt.Sprintf(`<linearGradient id="sun" x2="0" y2="1"><stop offset="0" stop-color="%s"/><stop offset=".55" stop-color="#ff8a5c"/><stop offset="1" stop-color="%s"/></linearGradient>`, th.Amber, th.Pink) +
		fmt.Sprintf(`<radialGradient id="sunglow"><stop offset=".6" stop-color="%s" stop-opacity=".35"/><stop offset="1" stop-color="%s" stop-opacity="0"/></radialGradient>`, th.Pink, th.Pink) +
		fmt.Sprintf(`<linearGradient id="horizonfade" x2="0" y2="1"><stop offset="0" stop-color="%s" stop-opacity=".9"/><stop offset="1" stop-color="%s" stop-opacity="0"/></linearGradient>`, th.HorizonGlow, th.BG) +
		fmt.Sprintf(`<mask id="sunstripes" maskUnits="userSpaceOnUse" x="0" y="0" width="%s" height="%s"><rect width="%s" height="%s" fill="#fff"/>%s</mask>`, n(W), n(H+200), n(W), n(H+200), stripes.String()) +
		fmt.Sprintf(`<clipPath id="floor"><rect y="%s" width="%s" height="%s"/></clipPath>`, n(HZ), n(W), n(H-HZ)) +
		fmt.Sprintf(`<pattern id="scan" width="4" height="4" patternUnits="userSpaceOnUse"><rect width="4" height="1" fill="#000" opacity="%s"/></pattern>`, th.ScanOp) +
		`<radialGradient id="vignette" r=".75"><stop offset=".6" stop-color="#000" stop-opacity="0"/><stop offset="1" stop-color="#000" stop-opacity=".7"/></radialGradient>` +
		city +
		`<pattern id="grille" width="3" height="3" patternUnits="userSpaceOnUse"><rect width="1" height="3" fill="#ff0040"/><rect x="1" width="1" height="3" fill="#00ff60"/><rect x="2" width="1" height="3" fill="#2050ff"/></pattern>` +
		`<linearGradient id="hum" x2="0" y2="1"><stop offset="0" stop-color="#fff" stop-opacity="0"/><stop offset=".5" stop-color="#dfffee" stop-opacity=".07"/><stop offset="1" stop-color="#fff" stop-opacity="0"/></linearGradient>` +
		fmt.Sprintf(`<linearGradient id="logo" x1="0" x2="1"><stop offset="0" stop-color="%s"/><stop offset=".5" stop-color="%s"/><stop offset="1" stop-color="%s"/></linearGradient>`, logo[0], logo[1], logo[2]) +
		fmt.Sprintf(`<linearGradient id="btn" x1="0" x2="1"><stop offset="0" stop-color="%s"/><stop offset="1" stop-color="%s"/></linearGradient>`, th.Pink, th.Teal) +
		"</defs>"
}
