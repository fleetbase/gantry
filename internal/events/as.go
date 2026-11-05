package events

import (
	"errors"

	"github.com/fleetbase/gantry/internal/failure"
)

func asFailure(err error, target **failure.Error) bool { return errors.As(err, target) }
