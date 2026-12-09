package main

import (
	"os"

	"okdisk/tests/soak"
)

func main() {
	os.Exit(soak.Main(os.Args[1:]))
}
