//go:build !unix && !windows

package main

import "os"

func privateAppFile(*os.File, os.FileInfo) bool { return false }
