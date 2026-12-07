package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Vector rejects an action request whose id_tag is outside the SDK range ("Invalid Action tag_id"); the
// proto default of 0 is out of range, so every action request must carry one. The official SDK reserves
// 2000001..3000000 for SDK-originated actions.
const (
	idTagMin = 2000001
	idTagMax = 3000000
)

var idTagSeq uint32

// nextIdTag returns a fresh action tag in [idTagMin, idTagMax], cycling when the range is exhausted.
func nextIdTag() int32 {
	n := atomic.AddUint32(&idTagSeq, 1) - 1
	return int32(idTagMin + n%(idTagMax-idTagMin+1))
}

const noRobot = "no robot paired with this pod (pair one in the Vector Escape Pod window first; pairing is browser-only)"

// botInfo mirrors wire-pod's jdocs/botSdkInfo.json (read-only here).
type botInfo struct {
	GlobalGUID string `json:"global_guid"`
	Robots     []struct {
		Esn       string `json:"esn"`
		IPAddress string `json:"ip_address"`
		GUID      string `json:"guid"`
		Activated bool   `json:"activated"`
		Name      string `json:"name"`
	} `json:"robots"`
}

// Robot is one resolved target: its serial, the address we dial and the bearer token.
type Robot struct {
	Esn, RecordedIP, IP, GUID, Name string
	Activated                       bool
}

func (a *App) robots() ([]Robot, error) {
	b, err := os.ReadFile(filepath.Join(a.DataDir, "chipper", "jdocs", "botSdkInfo.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s", noRobot)
		}
		return nil, fmt.Errorf("cannot read wire-pod bot info: %v", err)
	}
	var bi botInfo
	if err := json.Unmarshal(b, &bi); err != nil {
		return nil, fmt.Errorf("wire-pod bot info is not valid JSON: %v", err)
	}
	var out []Robot
	for _, r := range bi.Robots {
		guid := r.GUID
		if guid == "" {
			guid = bi.GlobalGUID
		}
		ip := r.IPAddress
		if a.RobotIP != "" {
			ip = a.RobotIP
		}
		out = append(out, Robot{Esn: r.Esn, RecordedIP: r.IPAddress, IP: ip, GUID: guid, Name: r.Name, Activated: r.Activated})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s", noRobot)
	}
	return out, nil
}

// pick resolves the target robot: the named serial, or the only one.
func (a *App) pick(serial string) (Robot, error) {
	rs, err := a.robots()
	if err != nil {
		return Robot{}, err
	}
	if serial == "" {
		if len(rs) == 1 {
			return rs[0], nil
		}
		var ids []string
		for _, r := range rs {
			ids = append(ids, r.Esn)
		}
		return Robot{}, fmt.Errorf("several robots are paired (%s); pass serial", strings.Join(ids, ", "))
	}
	for _, r := range rs {
		if strings.EqualFold(r.Esn, serial) {
			return r, nil
		}
	}
	return Robot{}, fmt.Errorf("serial %q is not paired with this pod", serial)
}

type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}
func (bearer) RequireTransportSecurity() bool { return true }

// Conn is a short-lived gRPC connection to one robot.
type Conn struct {
	vectorpb.ExternalInterfaceClient
	cc    *grpc.ClientConn
	Robot Robot
}

func (c *Conn) Close() { c.cc.Close() }

// dial opens a connection to the robot. The robot's cert is self-signed per robot, exactly as wire-pod
// treats it, so verification is skipped; the bearer token is what authenticates us to the robot.
func (a *App) dial(ctx context.Context, serial string) (*Conn, error) {
	r, err := a.pick(serial)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cc, err := grpc.DialContext(dctx, net.JoinHostPort(r.IP, a.RobotPort),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})),
		grpc.WithPerRPCCredentials(bearer(r.GUID)), grpc.WithBlock())
	if err != nil {
		return nil, fmt.Errorf("cannot reach robot %s at %s:%s: %v (behind a VM or bridge set the app's robot_ip config)", r.Esn, r.IP, a.RobotPort, err)
	}
	return &Conn{ExternalInterfaceClient: vectorpb.NewExternalInterfaceClient(cc), cc: cc, Robot: r}, nil
}

// withConn dials, runs fn and closes.
func (a *App) withConn(ctx context.Context, args Args, fn func(*Conn) (*Result, error)) (*Result, error) {
	c, err := a.dial(ctx, args.Str("serial"))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return fn(c)
}

// withControl acquires behavior control, runs fn, then always releases it. Motion, speech and animation
// RPCs do nothing without control. If another controller (wire-pod's UI) holds it, we say so.
func (a *App) withControl(ctx context.Context, args Args, fn func(context.Context, *Conn) (*Result, error)) (*Result, error) {
	return a.withConn(ctx, args, func(c *Conn) (*Result, error) {
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		st, err := c.BehaviorControl(sctx)
		if err != nil {
			return nil, fmt.Errorf("behavior control stream: %v", err)
		}
		if err := st.Send(&vectorpb.BehaviorControlRequest{RequestType: &vectorpb.BehaviorControlRequest_ControlRequest{
			ControlRequest: &vectorpb.ControlRequest{Priority: vectorpb.ControlRequest_OVERRIDE_BEHAVIORS}}}); err != nil {
			return nil, fmt.Errorf("behavior control request: %v", err)
		}
		granted := make(chan error, 1)
		ended := make(chan struct{})
		lost := make(chan struct{}) // closed when the robot acknowledges the release
		var lostOnce sync.Once
		go func() {
			defer close(ended)
			for {
				m, err := st.Recv()
				if err != nil {
					select {
					case granted <- err:
					default:
					}
					return
				}
				if m.GetControlLostEvent() != nil {
					lostOnce.Do(func() { close(lost) })
				}
				if m.GetControlGrantedResponse() != nil {
					select {
					case granted <- nil:
					default:
					}
				}
			}
		}()
		select {
		case err := <-granted:
			if err != nil {
				return nil, fmt.Errorf("behavior control not granted: %v", err)
			}
		case <-time.After(6 * time.Second):
			return nil, fmt.Errorf("behavior control not granted within 6s; another controller (the wire-pod UI?) may hold it")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() {
			st.Send(&vectorpb.BehaviorControlRequest{RequestType: &vectorpb.BehaviorControlRequest_ControlRelease{
				ControlRelease: &vectorpb.ControlRelease{}}})
			st.CloseSend()
			// Give the robot a moment to see the release and end the stream before the connection is torn
			// down, so the release is not lost to the close.
			select {
			case <-ended:
			case <-lost:
			case <-time.After(2 * time.Second):
			}
		}()
		return fn(ctx, c)
	})
}

// robotState reads one RobotState event from the event stream. A fresh stream sometimes delivers nothing
// before its deadline (robot busy or just woken), so it retries a few times before giving up.
func robotState(ctx context.Context, c *Conn) (*vectorpb.RobotState, error) {
	var last error
	for i := 0; i < robotStateAttempts; i++ {
		if ctx.Err() != nil {
			break
		}
		rs, err := robotStateOnce(ctx, c)
		if err == nil {
			return rs, nil
		}
		last = err
		time.Sleep(500 * time.Millisecond)
	}
	if last == nil {
		last = ctx.Err()
	}
	return nil, fmt.Errorf("%v (after %d tries)", last, robotStateAttempts)
}

const robotStateAttempts = 3

func robotStateOnce(ctx context.Context, c *Conn) (*vectorpb.RobotState, error) {
	sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	st, err := c.EventStream(sctx, &vectorpb.EventRequest{ListType: &vectorpb.EventRequest_WhiteList{
		WhiteList: &vectorpb.FilterList{List: []string{"robot_state"}}}})
	if err != nil {
		return nil, err
	}
	for {
		ev, err := st.Recv()
		if err != nil {
			return nil, fmt.Errorf("no robot_state event: %v", err)
		}
		if rs := ev.GetEvent().GetRobotState(); rs != nil {
			return rs, nil
		}
	}
}

func statusBits(s uint32) map[string]bool {
	f := func(b vectorpb.RobotStatus) bool { return s&uint32(b) != 0 }
	return map[string]bool{
		"moving": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOVING), "picked_up": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_PICKED_UP),
		"button_pressed": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_BUTTON_PRESSED), "falling": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_FALLING),
		"animating": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_ANIMATING), "on_charger": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_ON_CHARGER),
		"charging": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_CHARGING), "cliff_detected": f(vectorpb.RobotStatus_ROBOT_STATUS_CLIFF_DETECTED),
		"wheels_moving": f(vectorpb.RobotStatus_ROBOT_STATUS_ARE_WHEELS_MOVING), "being_held": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_BEING_HELD),
		"motion_detected": f(vectorpb.RobotStatus_ROBOT_STATUS_IS_MOTION_DETECTED), "calm_power_mode": f(vectorpb.RobotStatus_ROBOT_STATUS_CALM_POWER_MODE),
	}
}

// stopMotors zeroes the motors with its own short deadline, independent of the (possibly expired) tool context,
// so a robot that stopped answering can never hang the handler before control is released.
func (c *Conn) stopMotors() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	c.StopAllMotors(ctx, &vectorpb.StopAllMotorsRequest{})
}

// updateSettings posts a partial RobotSettings object to the robot's own HTTPS API (the gRPC gateway on the
// same port as the SDK), authenticated like the SDK: bearer = robot GUID, per-robot self-signed cert.
func (a *App) updateSettings(ctx context.Context, r Robot, settings map[string]any) error {
	body, err := json.Marshal(map[string]any{"update_settings": true, "settings": settings})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+net.JoinHostPort(r.IP, a.RobotPort)+"/v1/update_settings", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.GUID)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}).Do(req)
	if err != nil {
		return fmt.Errorf("cannot write settings to robot %s at %s: %v", r.Esn, r.IP, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("robot %s refused the settings update: HTTP %d", r.Esn, resp.StatusCode)
	}
	// The robot can reject with HTTP 200 and the reason in the body (ERROR_UPDATE_IN_PROGRESS, FORBIDDEN...).
	var out struct {
		Code   any `json:"code"`
		Status struct {
			Code any `json:"code"`
		} `json:"status"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) == nil {
		for _, c := range []any{out.Code, out.Status.Code} {
			switch v := c.(type) {
			case string:
				if v == "ERROR_UPDATE_IN_PROGRESS" || v == "FORBIDDEN" || v == "NOT_FOUND" {
					return fmt.Errorf("robot %s refused the settings update: %s (retry in a moment)", r.Esn, v)
				}
			case float64:
				if v == 1 && c == out.Code || v >= 100 {
					return fmt.Errorf("robot %s refused the settings update: code %v", r.Esn, v)
				}
			}
		}
	}
	return nil
}
