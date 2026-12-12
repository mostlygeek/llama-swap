package main

import (
	"encoding/xml"
	"io"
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
