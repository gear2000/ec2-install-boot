//go:build !stage1

package main

func init() {
	commands = append(commands, command{
		name:  "ui",
		args:  "[--listen 127.0.0.1:8484]",
		about: "Serve the UI and the JSON API on localhost.",
		flags: "",
		run:   runUI,
	})
}