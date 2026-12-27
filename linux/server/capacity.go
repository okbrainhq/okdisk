package server

import (
	"errors"
	"strconv"
)

const MaxInt63 = int64((uint64(1) << 63) - 1)

var capacityFields = []string{
	"total_bytes", "free_bytes", "available_bytes",
	"total_files", "free_files", "available_files",
}

func QueryCapacity(svc *Service, dirID string, writeScratch int64) (map[string]any, *HTTPError) {
	reserve, budget := svc.Budget.CapacityBudget()
	if reserve > MaxInt63 {
		reserve = MaxInt63
	}
	if budget > MaxInt63 {
		budget = MaxInt63
	}
	if writeScratch > MaxInt63 {
		writeScratch = MaxInt63
	}
	res, err := svc.Cli.Run("capacity", dirID, svc.UploadDir,
		strconv.FormatInt(reserve, 10),
		strconv.FormatInt(budget, 10),
		strconv.FormatInt(writeScratch, 10),
	)
	if err != nil {
		var ce *CliError
		if errors.As(err, &ce) {
			if ce.Code == "not_found" {
				return nil, NewHTTPError(404, "dir_not_found", "directory not found", nil)
			}
			if ce.Code == "unknown_command" {
				return nil, NewHTTPError(501, "not_supported", "capacity is not supported by this core", nil)
			}
			return nil, NewHTTPError(ce.HTTPStatus(), "capacity_unavailable", "could not query directory capacity", nil)
		}
		return nil, NewHTTPError(500, "capacity_unavailable", "could not query directory capacity", nil)
	}
	vals := make([]int64, len(capacityFields))
	for i, k := range capacityFields {
		v, ok := jsonInt(res[k])
		if !ok || v < 0 || v > MaxInt63 {
			return nil, NewHTTPError(500, "cli_bad_output", "invalid core capacity counters", nil)
		}
		vals[i] = v
	}
	if !(vals[2] <= vals[1] && vals[1] <= vals[0] && vals[5] <= vals[4] && vals[4] <= vals[3]) {
		return nil, NewHTTPError(500, "cli_bad_output", "invalid core capacity counters", nil)
	}
	out := make(map[string]any, len(capacityFields))
	for i, k := range capacityFields {
		out[k] = vals[i]
	}
	return out, nil
}
