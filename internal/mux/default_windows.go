//go:build windows

package mux

func defaultMux(name string) Multiplexer {
	if name == "tmux" {
		return tmux{}
	}
	return none{}
}
