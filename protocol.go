package main

import "errors"

const maxResult = 256 << 20
const maxJob = 1 << 20
const maxHTTPError = 4096
const protocolVersion = "5"

var errToolchain = errors.New("worker compiler version or target does not match client")

type invocation struct {
	Dir  string
	Args []string
	Env  []string
}

type job struct {
	Dir       string
	Compiler  string
	Args      []string
	Env       []string
	Roots     []string
	Outputs   []string
	Toolchain string
	depfile   string
	options   *compileOptions
}

type result struct {
	Code   int
	Stdout []byte
	Stderr []byte
	Files  map[string][]byte
}

type wireResult struct {
	result
	Error string
}

func packResult(out result, err error) wireResult {
	if err == nil {
		return wireResult{result: out}
	}
	out.Code = 1
	return wireResult{result: out, Error: err.Error()}
}

func (w wireResult) unpack() (result, error) {
	if w.Error == "" {
		return w.result, nil
	}
	w.Code = 0
	return w.result, errors.New(w.Error)
}

type fileRequest func([]string) error

type transferReply struct {
	Missing []string    `json:"missing,omitempty"`
	Result  *wireResult `json:"result,omitempty"`
}
