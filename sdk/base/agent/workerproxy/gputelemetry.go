package workerproxy

import (
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"time"
)

var gpuUtilization = regexp.MustCompile(`"Device Utilization %"\s*=\s*([0-9]+)(?:[,}\s]|$)`)

func sampleHostGPUPercent() *float64 {
	if runtime.GOOS != "darwin" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-d", "1", "-c", "IOAccelerator", "-l").Output()
	if err != nil {
		return nil
	}
	return parseGPUPercent(output)
}

func parseGPUPercent(output []byte) *float64 {
	// A host with several accelerators reports the busiest device.
	var busiest *float64
	for _, match := range gpuUtilization.FindAllSubmatch(output, -1) {
		value, err := strconv.ParseFloat(string(match[1]), 64)
		if err == nil && value <= 100 && (busiest == nil || value > *busiest) {
			busiest = &value
		}
	}
	return busiest
}
