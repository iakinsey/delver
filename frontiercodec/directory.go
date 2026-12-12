package frontiercodec

import "os"

func makeDestination(path string) error { return os.Mkdir(path, 0700) }
