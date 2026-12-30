package server

import "net/http"

// gufoMediaJobs are the experimental media routes of Gufo that answer with a
// job. Each route has the job requests and statuses of /v1/videos under its
// own path. Image upscaling answers with the image, so it is an ordinary route.
// https://github.com/gufo-org/gufo/blob/main/docs/server/media.md
var gufoMediaJobs = []*generationAPI{
	gufoJobs("/v1/audio/music", "/score"),
	gufoJobs("/v1/audio/sound-effects"),
	gufoJobs("/v1/3d/generations"),
}

func gufoJobs(path string, extras ...string) *generationAPI {
	return &generationAPI{
		createPath:   path,
		jobsPath:     path,
		cancelMethod: http.MethodDelete,
		status:       videoStatus,
		extras:       extras,
	}
}
