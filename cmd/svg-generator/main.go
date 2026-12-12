// svg-generator writes the animated 60 second llama-swap tour used in the
// README (docs/assets/ui-tour.svg) and its reduced motion still.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// stillAt is where the reduced motion still is paused, in timeline units:
// the end card.
const stillAt = 57.6

func build(th theme, still bool) string {
	b := newBuilder(th)
	city := ""
	if th.Name == "hackers" {
		city = b.hackersCity()
	}
	var body strings.Builder
	fmt.Fprintf(&body, `<rect width="%s" height="%s" fill="%s"/>`, n(W), n(H), th.BG)
	body.WriteString(b.backdrop(0.5, 120))
	if th.Name == "hackers" {
		body.WriteString(b.hexRain())
	}
	body.WriteString(b.sceneHook())
	body.WriteString(b.sceneDeploy())
	body.WriteString(b.sceneServers())
	body.WriteString(b.sceneRehook())
	body.WriteString(b.sceneMetrics())
	body.WriteString(b.scenePlayground())
	body.WriteString(b.sceneInstall())
	for i, c := range chapters {
		body.WriteString(b.chapterSlam(c.t, i+1, c.title))
	}
	body.WriteString(b.overlays())
	if th.Name == "hackers" {
		body.WriteString(b.hud())
		body.WriteString(b.crt())
	}
	fmt.Fprintf(&body, `<rect width="%s" height="%s" fill="url(#scan)" pointer-events="none"/>`, n(W), n(H))

	style := "text{white-space:pre;font-family:" + th.Font + "}" +
		fmt.Sprintf("@media (prefers-reduced-motion:reduce){*{animation-play-state:paused!important;animation-delay:-%ss!important}}", n(58*Play/T)) +
		strings.Join(b.css, "") + strings.Join(b.rawCSS, "")
	if still {
		style += fmt.Sprintf("*{animation-play-state:paused!important;animation-delay:-%ss!important}", n(stillAt*Play/T))
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%s" height="%s" viewBox="0 0 %s %s" role="img" xml:space="preserve" aria-labelledby="t d">`,
		n(W), n(H), n(W), n(H)) +
		`<title id="t">llama-swap in 2 minutes</title>` +
		`<desc id="d">Five reasons to use llama-swap: one binary and one config file, works with any local AI server, ` +
		`metrics and request captures, a built-in playground, and installs with Homebrew, WinGet or Docker.</desc>` +
		"<style>" + style + "</style>" + b.defs(city) + body.String() + "</svg>"
}

func main() {
	names := make([]string, 0, len(themes))
	for k := range themes {
		names = append(names, k)
	}
	sort.Strings(names)
	themeName := flag.String("theme", "hackers", "visual theme: "+strings.Join(names, ", "))
	out := flag.String("o", "build/ui-tour.svg", "animated SVG output path")
	stillOut := flag.String("still", "build/ui-tour-still.svg", "reduced motion still output path, empty to skip")
	flag.Parse()

	th, ok := themes[*themeName]
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown theme %q, choose one of: %s\n", *themeName, strings.Join(names, ", "))
		os.Exit(2)
	}
	write := func(path string, still bool) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		data := build(th, still)
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("%s %d bytes\n", path, len(data))
	}
	write(*out, false)
	if *stillOut != "" {
		write(*stillOut, true)
	}
}
