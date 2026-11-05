package support

import (
	"io/fs"
	"testing/fstest"
)

func emptyFS() fs.FS { return fstest.MapFS{"compose.yml": {Data: []byte("services: {}\n")}} }
