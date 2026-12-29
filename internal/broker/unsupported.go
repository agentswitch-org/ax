//go:build !darwin && !linux

package broker

import (
	"context"
	"errors"
)

var errUnavailable = errors.New("managed Sessions require macOS or Linux")

type Client struct{}
type NativeClient struct{}

func PhysicalViewers(context.Context) ([]int, error) { return nil, nil }

func Available() bool                                                       { return false }
func Start(context.Context, Spec) (Info, error)                             { return Info{}, errUnavailable }
func Serve(context.Context) error                                           { return errUnavailable }
func Lookup(string) (Info, bool)                                            { return Info{}, false }
func LookupRouted(string) (Info, bool)                                      { return Info{}, false }
func LookupClients(context.Context, string, string, string) *ClientRegistry { return nil }
func List() []Info                                                          { return nil }
func Census() []Info                                                        { return nil }
func AncestorRuns([]int) []Info                                             { return nil }
func Attach(context.Context, string, string, ViewerPicker) error            { return errUnavailable }
func Stop(context.Context, string, string) error                            { return errUnavailable }
func StopOMPReady(context.Context, Info, uint64) error                      { return errUnavailable }
func StopForPermissions(context.Context, Info, uint64) error                { return errUnavailable }
func StopForUpgrade(context.Context, Info, uint64) error                    { return errUnavailable }
func StopLegacyOMPForUpgrade(context.Context, Info, uint64) error           { return errUnavailable }
func (*Client) Close() error                                                { return nil }
func (*Client) Read([]byte) (int, error)                                    { return 0, errUnavailable }
func (*Client) Write([]byte) (int, error)                                   { return 0, errUnavailable }
func (*Client) Resize(uint16, uint16) error                                 { return errUnavailable }
func RegisterNativeClient(context.Context, string, string) (*NativeClient, error) {
	return nil, errUnavailable
}
func (*NativeClient) Close() error                           { return nil }
func (*NativeClient) Done() <-chan struct{}                  { return nil }
func WithTerminalOrigin(ctx context.Context) context.Context { return ctx }
func AttachTerminal(context.Context, string, string, ViewerPicker) (Info, error) {
	return Info{}, errUnavailable
}
func SendReadyAllowError(context.Context, string, string, string, uint64) (uint64, error) {
	return 0, errUnavailable
}
func AttachPopup(context.Context, string, string, string, ViewerPicker) error { return errUnavailable }
func Open(context.Context, string, string, uint16, uint16) (*Client, error) {
	return nil, errUnavailable
}
func Send(context.Context, string, string, string, bool, bool) error { return errUnavailable }
func Readiness(context.Context, string, string) (ReadyStatus, error) {
	return ReadyStatus{}, errUnavailable
}
func SendReady(context.Context, string, string, string, uint64) (uint64, error) {
	return 0, errUnavailable
}
func InterruptReady(context.Context, string, string, uint64) (uint64, error) {
	return 0, errUnavailable
}
