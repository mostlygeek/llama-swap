package main

import (
	"encoding/xml"
	"io"
	"os"
	"strings"
	"testing"
)

func TestSVGGenerator_OutputIsValidXML(t *testing.T) {
	for name, th := range themes {
		for _, still := range []bool{false, true} {
			d := xml.NewDecoder(strings.NewReader(build(th, still)))
			for {
				_, err := d.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("theme %s still=%v: %v", name, still, err)
				}
			}
		}
	}
}

func TestSVGGenerator_IsDeterministic(t *testing.T) {
	th := themes["hackers"]
	if build(th, false) != build(th, false) {
		t.Fatal("two builds differ")
	}
}

func TestSVGGenerator_AssetsAreCurrent(t *testing.T) {
	th := themes["hackers"]
	for path, still := range map[string]bool{
		"../../docs/assets/ui-tour.svg":       false,
		"../../docs/assets/ui-tour-still.svg": true,
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != build(th, still) {
			t.Errorf("%s is out of date, run: go run ./cmd/svg-generator", path)
		}
	}
}
