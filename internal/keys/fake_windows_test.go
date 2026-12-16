package keys

import "os"

func killSelf() { os.Exit(137) }

func alive(int) bool { return false }
