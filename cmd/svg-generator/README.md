# svg-generator

`svg-generator` writes the animated 2 minute tour at the top of the README,
`docs/assets/ui-tour.svg`, and the still frame shown when a reader prefers
reduced motion, `docs/assets/ui-tour-still.svg`.

## Why use this?

The tour is about 430KB of generated SVG. Editing it by hand is impractical, so
change the script here and regenerate. The SVG uses only CSS animation, so it
plays on GitHub without scripts.

Every animation runs on one shared clock. Pausing all animations and
seeking them (`document.getAnimations()`) renders any frame exactly, which is
how `frames.mjs` turns the SVG into video.

## Usage

From the repository root:

```bash
go run ./cmd/svg-generator
```

That writes `build/ui-tour.svg` and `build/ui-tour-still.svg`. Check the
result in a browser, then copy them over the files in `docs/assets/` when you
want to update the README.

| flag | default | meaning |
| --- | --- | --- |
| `-theme` | `hackers` | `hackers` (green phosphor, CRT) or `laser` (synthwave) |
| `-o` | `build/ui-tour.svg` | animated SVG output |
| `-still` | `build/ui-tour-still.svg` | reduced motion still, empty to skip |

Try the other theme:

```bash
go run ./cmd/svg-generator -theme laser -o build/tour-laser.svg -still ""
```

## Editing the tour

- `scenes.go` holds the timeline: the chapters, the captions and one function
  per scene. Times are timeline units from 0 to `T` (60). The clock plays
  them over `Play` seconds (120), so change `Play` in `engine.go` to make the
  whole tour faster or slower.
- `engine.go` has the helpers. `life(t0, t1, ...)` fades an element in and
  out, `anim(...)` takes raw keyframes, `typed` and `counter` do typewriter
  text and counting numbers.
- `theme.go` holds the palettes, the backdrops and the CRT overlay.

Keep effects cheap. Blur filters, animated noise and many moving glyphs make
browsers redraw slowly and the tour stutters.

## Render a video

Needs Node with the `ui/` dependencies installed, and ffmpeg.

```bash
node cmd/svg-generator/frames.mjs build/ui-tour.svg build/tour-frames
ffmpeg -framerate 30 -i build/tour-frames/f%05d.png -c:v libx264 -pix_fmt yuv420p \
  -movflags +faststart -crf 25 build/tour.mp4
```

The grid floor scroll and the hex rain run on their own short loops, not the
shared clock, so they don't line up exactly from frame to frame in a render.
