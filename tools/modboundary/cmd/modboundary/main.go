package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/mediusfy/modulex/tools/modboundary"
)

func main() {
	singlechecker.Main(modboundary.Analyzer)
}
