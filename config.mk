# radar version
VERSION = 0.1.0

APP = radar

# paths
PREFIX ?= /usr/local

# tools
GO = go

# flags
# -s: disable symbol table
# -w: disable DWARF generation
# -X: inject version string
LDFLAGS = -s -w -X main.Version=$(VERSION)
