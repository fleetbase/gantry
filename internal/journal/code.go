package journal

import "github.com/fleetbase/gantry/internal/failure"

func failureCode(err error) failure.Code { return failure.CodeOf(err) }
