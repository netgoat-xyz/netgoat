module netgoat.xyz/agent

go 1.27.5

require (
	github.com/dop251/goja v0.0.0-20261216232457-32574441cf84
	github.com/evanw/esbuild v0.28.2
	github.com/rs/zerolog v1.35.1
	golang.org/x/crypto v0.62.0
	golang.org/x/net v0.65.0
	gopkg.in/yaml.v3 v3.0.1
	modernc.org/sqlite v1.64.0
	netgoat.xyz/wafscript v0.0.0
)

replace netgoat.xyz/wafscript => ../../wafscript

require (
	github.com/dlclark/regexp2/v2 v2.14.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/go-sourcemap/sourcemap v2.1.4+incompatible // indirect
	github.com/google/pprof v0.0.0-20261213200306-ca7c90aa472b // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.2.1 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	modernc.org/libc v1.83.2 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.13.2 // indirect
)
