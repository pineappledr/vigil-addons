module github.com/pineapple/vigil-addons/burn-in

go 1.26.11

require (
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/pineappledr/vigil-addons/shared/addonutil v0.0.0
	github.com/pineappledr/vigil-addons/shared/vigilclient v0.0.0
)

require golang.org/x/net v0.63.0 // indirect

replace (
	github.com/pineappledr/vigil-addons/shared/addonutil => ../shared/addonutil
	github.com/pineappledr/vigil-addons/shared/vigilclient => ../shared/vigilclient
)
