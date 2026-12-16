package common

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	RoleCombined    = "all"
	RoleAPIOnly     = "api"
	RoleMediaWorker = "media-worker"
)

func ProcessRole() string {
	role := strings.TrimSpace(os.Getenv("EASYTV_ROLE"))
	if role == "" {
		return RoleCombined
	}
	return role
}
func MediaConcurrency() (int, error) {
	switch ProcessRole() {
	case RoleAPIOnly:
		return 0, nil
	case RoleCombined, RoleMediaWorker:
	default:
		return 0, fmt.Errorf("invalid EASYTV_ROLE: choose all, api or media-worker")
	}
	n, err := strconv.Atoi(GetEnvOrDefaultString("MEDIA_WORKER_CONCURRENCY", "1"))
	if err != nil || n < 1 || n > 16 {
		return 0, fmt.Errorf("MEDIA_WORKER_CONCURRENCY must be 1..16")
	}
	return n, nil
}
