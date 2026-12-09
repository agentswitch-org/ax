//go:build unix

package mux

func defaultMux(string) Multiplexer { return tmux{} }
