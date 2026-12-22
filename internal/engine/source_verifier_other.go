//go:build !darwin && !linux

package engine

type sourceVerifier struct{}

func enableSourceVerification(any) *sourceVerifier { return nil }

func (*sourceVerifier) enter(string) func() { return func() {} }
