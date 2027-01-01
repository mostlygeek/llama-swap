package server

import (
	"fmt"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/tidwall/gjson"
)

// Image and video jobs share one status and cancellation API.
const (
	sdcppImagesPath = "/sdcpp/v1/img_gen"
	sdcppVideosPath = "/sdcpp/v1/vid_gen"
)

// sdcppJobs is the native API of stable-diffusion.cpp's sd-server.
// https://github.com/leejet/stable-diffusion.cpp/blob/master/examples/server/api.md
var sdcppJobs = &generationAPI{
	createPath:    sdcppVideosPath,
	jobsPath:      "/sdcpp/v1/jobs",
	cancelMethod:  http.MethodPost,
	cancelSuffix:  "/cancel",
	slowCancel:    true,
	status:        sdcppStatus,
	inlineResult:  true,
	ownModelParam: true, // an object that selects one of sd-server's recipes
}

func sdcppStatus(body []byte) (async.Status, error) {
	status := async.Status{Progress: -1}
	switch name := gjson.GetBytes(body, "status").String(); name {
	case "queued":
		status.State = async.Queued
	case "generating":
		status.State = async.Running
		status.Progress = sdcppProgress(gjson.GetBytes(body, "progress"))
	case "completed":
		status.State = async.Completed
	case "failed", "cancelled":
		status.State = async.Failed
	default:
		return status, fmt.Errorf("unknown job status %q", name)
	}
	return status, nil
}

// sdcppProgress returns the percentage of sampling steps done. sd-server counts
// each stage and sampling pass from zero, so a model with several passes, such
// as Wan 2.2, starts over with each one. The other stages are left out because
// they are short or not counted.
func sdcppProgress(progress gjson.Result) int {
	total := progress.Get("total").Int()
	if progress.Get("stage").String() != "sampling" || total <= 0 {
		return -1
	}
	return int(min(max(progress.Get("completed").Int()*100/total, 0), 100))
}
