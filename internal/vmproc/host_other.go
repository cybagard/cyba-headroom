//go:build !darwin

package vmproc

import (
	"context"
	"fmt"
	"runtime"
)

// Host is unsupported off macOS.
type Host struct{}

var errUnsupported = fmt.Errorf("vmproc is macOS-only, not %s", runtime.GOOS)

// VMPIDs implements System.
func (Host) VMPIDs() ([]int, error) { return nil, errUnsupported }

// KernelFootprint implements System.
func (Host) KernelFootprint(int) (uint64, error) { return 0, errUnsupported }

// Run implements System.
func (Host) Run(context.Context, string, ...string) ([]byte, error) { return nil, errUnsupported }

// ProcessesNamed implements tart.Procs.
func (Host) ProcessesNamed(string) ([]Process, error) { return nil, errUnsupported }

// Cwd implements tart.Procs.
func (Host) Cwd(context.Context, int) (string, error) { return "", errUnsupported }

// Footprint implements lmstudio.Procs.
func (Host) Footprint(context.Context, int) (uint64, error) { return 0, errUnsupported }

// Tree implements lmstudio.Procs.
func (Host) Tree(int) ([]Process, error) { return nil, errUnsupported }

// Footprints implements lmstudio.Procs.
func (Host) Footprints(context.Context, ...int) (uint64, error) { return 0, errUnsupported }

// PathOf implements agents.Procs.
func (Host) PathOf(int) (string, error) { return "", errUnsupported }

// Descendants implements agents.Procs.
func (Host) Descendants(int) ([]Process, error) { return nil, errUnsupported }
