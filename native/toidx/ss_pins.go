package main

// ss_pins.go: the Python modules the SessionStart port mirrors. The native run
// answers only while the plugin under the hook's root holds exactly these
// blobs (pinsMatch); any other version of them goes to the Python runner.
//
// Regenerate a blob id with: git hash-object <path>

var ssOwnPins = []struct{ rel, blob string }{
	{"hooks/sessionstart_runner.py", "86229cbb71a3f05003a21e6683d091ab69d55c8b"},
	{"hooks/module_runner.py", "0a85e520db5d6d152189b570df46176f2eb18162"},
	{"hooks/run.py", "a9e4c5f0a9600eee0d57e6d3656e6e5d8476df21"},
	{"skills/token-optimizer/scripts/codemap_hint.py", "f27c986377169c8d3926080f0334466df1bde0c0"},
	{"skills/token-optimizer/scripts/settings_backup.py", "42f52f9f20386c2dd856bb0bb91cbd367176e10c"},
	{"skills/token-optimizer/scripts/_measure/routing_default.py", "1f00f8afe8bfad5598f785155d9928fd8166feb3"},
	{"skills/token-optimizer/scripts/_measure/setup_budget_monitor.py", "6b2b2aab4e419aeef6e3fa7bd6504fd5d9edf4b8"},
	{"skills/token-optimizer/scripts/_measure/config_cache.py", "643bcd75ff028338c5523b7b2023e3aa6c035550"},
}

// ssPins: the own modules plus every module of the PostToolUse engine that the
// ensure-health / quality-cache / compact-restore ports reach (the same set
// the quality tick pins).
func ssPins() []struct{ rel, blob string } {
	pins := append([]struct{ rel, blob string }(nil), ssOwnPins...)
	pins = append(pins, ssRoutingPins...)
	pins = append(pins, ssCodemapPins...)
	pins = append(pins, ssCompactPins...)
	have := map[string]bool{}
	var uniq []struct{ rel, blob string }
	for _, p := range pins {
		if !have[p.rel] {
			have[p.rel] = true
			uniq = append(uniq, p)
		}
	}
	pins = uniq
	for _, p := range postToolNativePins {
		if !have[p.rel] {
			pins = append(pins, p)
		}
	}
	return pins
}
