//go:build !darwin

package service

func launchdUserDomain() string { return "gui/0" }
