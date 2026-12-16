// Benchmark-only module: builds the Go baseline for pilot/compare/run.sh from the
// production okdisk/server package in ../../../linux. Nothing outside this benchmark uses it.
module okdisk-pilot-goinsights

go 1.22

require okdisk v0.0.0-00010101000000-000000000000

replace okdisk => ../../../linux
