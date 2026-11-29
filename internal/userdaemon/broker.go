package userdaemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-extras/goplsd/internal/service"
)

func probeBroker(ctx context.Context, runtimeDir, instance string) error {
	return brokerCall(ctx, runtimeDir, "status", instance)
}
func shutdownBroker(ctx context.Context, runtimeDir, instance string) error {
	return brokerCall(ctx, runtimeDir, "shutdown", instance)
}

func brokerCall(parent context.Context, runtimeDir, operation, instance string) (err error) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	conn, err := service.Dial(ctx, runtimeDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.New("management operation requires a deadline")
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		if err := conn.SetDeadline(time.Now()); err != nil {
			return
		}
	})
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	if err := json.NewEncoder(conn).Encode(service.Request{Version: service.ProtocolVersion, Operation: operation, ExpectedInstance: instance, Limit: 1}); err != nil {
		return err
	}
	line, err := bufio.NewReaderSize(conn, 4<<20+1).ReadSlice('\n')
	if err != nil {
		return err
	}
	var response service.Response
	if err := json.Unmarshal(line, &response); err != nil {
		return err
	}
	if response.Version != service.ProtocolVersion {
		return errors.New("unsupported broker management version")
	}
	if response.Error != nil {
		return fmt.Errorf("broker %s: %s", operation, response.Error.Code)
	}
	if operation == "status" {
		data, err := json.Marshal(response.Result)
		if err != nil {
			return err
		}
		var status struct {
			InstanceID string `json:"instanceId"`
		}
		if err := json.Unmarshal(data, &status); err != nil {
			return err
		}
		if instance == "" || status.InstanceID != instance {
			return errors.New("broker belongs to a different installation")
		}
	}
	return nil
}

func waitFor(ctx context.Context, action func(context.Context) error) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		last = action(probeCtx)
		cancel()
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), last)
		case <-ticker.C:
		}
	}
}
