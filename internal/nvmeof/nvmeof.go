/*
Copyright 2025 The Ceph-CSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package nvmeof

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"slices"
	"syscall"

	pb "github.com/ceph/ceph-nvmeof/lib/go/nvmeof"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	nvmeoferrors "github.com/ceph/ceph-csi/internal/nvmeof/errors"
	"github.com/ceph/ceph-csi/internal/util/log"
)

// GatewayAddress holds the address and port of the NVMe-oF gateway.
// This is used to connect to the gateway server.
// It is also used to specify the address and port of listeners.
type GatewayAddress struct {
	Address string `json:"address"`
	Port    uint32 `json:"port"`
}

func (ga GatewayAddress) String() string {
	return fmt.Sprintf("%s:%d", ga.Address, ga.Port)
}

// ListenerDetails holds the listener information for a subsystem.
type ListenerDetails struct {
	GatewayAddress
	Hostname      string `json:"hostname"`
	AddressFamily string `json:"adrfam,omitempty"`
}

const (
	addressFamilyIPv4 = "ipv4"
	addressFamilyIPv6 = "ipv6"
)

func (ga ListenerDetails) String() string {
	return fmt.Sprintf("%s:%d (%s)", ga.Address, ga.Port, ga.Hostname)
}

// addressFamily returns the configured or inferred listener address family.
// It infers the family from an IP address, validates an explicitly configured
// family against that address, and defaults to IPv4 when neither identifies one.
func (listener ListenerDetails) addressFamily() (pb.AddressFamily, error) {
	address := net.ParseIP(listener.Address)
	family := pb.AddressFamily_ipv4
	if address != nil && address.To4() == nil {
		family = pb.AddressFamily_ipv6
	}
	if listener.AddressFamily == "" {
		return family, nil
	}

	switch listener.AddressFamily {
	case addressFamilyIPv4:
		if address != nil && family != pb.AddressFamily_ipv4 {
			return family, fmt.Errorf(
				"listener address %q does not match adrfam %q",
				listener.Address,
				listener.AddressFamily,
			)
		}
	case addressFamilyIPv6:
		if address != nil && family != pb.AddressFamily_ipv6 {
			return family, fmt.Errorf(
				"listener address %q does not match adrfam %q",
				listener.Address,
				listener.AddressFamily,
			)
		}
		family = pb.AddressFamily_ipv6
	default:
		return family, fmt.Errorf(
			"unsupported listener adrfam %q: expected ipv4 or ipv6",
			listener.AddressFamily,
		)
	}

	return family, nil
}

func (listener *ListenerDetails) setDefaults() error {
	var (
		family pb.AddressFamily
		err    error
	)
	switch {
	case listener.Address != "" || listener.AddressFamily != "":
		family, err = listener.addressFamily()
	default:
		family, err = resolveAddressFamily(listener.Hostname)
		if err != nil {
			family = pb.AddressFamily_ipv4
			err = nil
		}
	}
	if err != nil {
		return err
	}
	listener.AddressFamily = family.String()
	if listener.Port == 0 {
		listener.Port = 4420
	}
	if listener.Address == "" {
		listener.Address = "0.0.0.0"
		if family == pb.AddressFamily_ipv6 {
			listener.Address = "::"
		}
	}

	return nil
}

func resolveAddressFamily(host string) (pb.AddressFamily, error) {
	addresses, err := net.LookupHost(host)
	if err != nil {
		return pb.AddressFamily_ipv4, fmt.Errorf("failed to resolve %s: %w", host, err)
	}

	return addressFamilyFromAddresses(host, addresses)
}

func addressFamilyFromAddresses(host string, addresses []string) (pb.AddressFamily, error) {
	for _, address := range addresses {
		ip := net.ParseIP(address)
		if ip == nil {
			continue
		}
		if ip.To4() != nil {
			return pb.AddressFamily_ipv4, nil
		}

		return pb.AddressFamily_ipv6, nil
	}

	return pb.AddressFamily_ipv4, fmt.Errorf("no valid IP addresses for %s", host)
}

// Config holds gateway client configuration.
type GatewayConfig = GatewayAddress

// GatewayClient wraps the gRPC client and connection details.
type GatewayRpcClient struct {
	config    *GatewayConfig
	conn      *grpc.ClientConn
	client    pb.GatewayClient // protobuf client
	maxSerial *big.Int         // Maximum allowed serial number for subsystems.
}

// TODO: Move this to a util package?
const (
	MaxAllowedSubsystemSerialNumber = 99999999999999
	RandomNumberOffset              = 2 // skip reserved identifiers 0 and 1

	// defaultGatewayPort is the default port for the NVMe-oF gateway management API.
	defaultGatewayPort uint32 = 5500
)

// NewGatewayRpcClient creates a new gateway client.
func NewGatewayRpcClient(config *GatewayConfig) (*GatewayRpcClient, error) {
	if config.Port == 0 {
		config.Port = defaultGatewayPort
	}
	client := &GatewayRpcClient{
		config:    config,
		maxSerial: big.NewInt(MaxAllowedSubsystemSerialNumber - RandomNumberOffset),
	}

	err := client.connect()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to gateway: %w", err)
	}

	return client, nil
}

// Destroy closes the gateway connection.
func (c *GatewayRpcClient) Destroy() error {
	var err error

	// Close connection if it exists
	if c.conn != nil {
		err = c.conn.Close()
		c.conn = nil
	}
	// Clear client reference
	c.client = nil
	// Clear config to prevent reuse
	c.config = nil

	return err
}

// CreateNamespace creates a namespace in a subsystem.
func (gw *GatewayRpcClient) CreateNamespace(
	ctx context.Context,
	subsystemNQN string,
	poolName, radosNamespace, imageName string,
) (uint32, error) {
	log.DebugLog(ctx, "Creating namespace for RBD %s/%s in subsystem %s",
		poolName, imageName, subsystemNQN)

	req := &pb.NamespaceAddReq{
		SubsystemNqn: subsystemNQN,
		RbdPoolName:  poolName,
		RbdImageName: imageName,
		BlockSize:    4096, // TODO: Make this configurable ??
		// Nsid:              nil,
		// Uuid:              nil,
		// Anagrpid:          nil,
		// CreateImage:       nil,
		// Size:              nil,
		// Force:             nil,
		// NoAutoVisible:     nil, // TODO: if we use only one subsystem for all volumes, we probably want to set this to true
		// TrashImage:        nil,
		// DisableAutoResize: nil,
		// ReadOnly:          nil,
	}
	if radosNamespace != "" {
		req.RadosNamespaceName = &radosNamespace
	}
	resp, err := gw.client.NamespaceAdd(ctx, req)
	switch {
	case err != nil:
		return 0, fmt.Errorf("failed to create namespace for %s/%s: %w", poolName, imageName, err)
	case resp.GetStatus() == int32(syscall.EEXIST):
		return gw.findExistingNamespace(ctx, subsystemNQN, poolName, imageName)
	case resp.GetStatus() != 0:
		return 0, fmt.Errorf("gateway NamespaceAdd returned error: %s", resp.GetErrorMessage())
	}
	log.DebugLog(ctx, "Namespace created with NSID: %d", resp.GetNsid())

	return resp.GetNsid(), nil
}

// DeleteNamespace deletes a namespace from a subsystem.
func (gw *GatewayRpcClient) DeleteNamespace(ctx context.Context, subsystemNQN string, namespaceID uint32) error {
	log.DebugLog(ctx, "Deleting namespace %d from subsystem %s", namespaceID, subsystemNQN)

	req := &pb.NamespaceDeleteReq{
		SubsystemNqn: subsystemNQN,
		Nsid:         namespaceID,
	}

	status, err := gw.client.NamespaceDelete(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to delete namespace %d: %w", namespaceID, err)
	}
	switch {
	case status.GetStatus() == 0:
		log.DebugLog(ctx, "Namespace deleted successfully: %d", namespaceID)

		return nil

	case status.GetStatus() == int32(syscall.ENOENT):
		log.DebugLog(ctx, "The subsystem %s that contains namespace %d already deleted (not found)",
			subsystemNQN, namespaceID)

		return nil // Subsystem (and Namespace) are already deleted, no error
	case status.GetStatus() == int32(syscall.ENODEV):
		log.DebugLog(ctx, "The namespace %d already deleted (not found)",
			subsystemNQN, namespaceID)

		return nil // Namespace is already deleted, no error
	default:
		return fmt.Errorf("gateway NamespaceDelete returned error (status=%d): %s",
			status.GetStatus(), status.GetErrorMessage())
	}
}

// NamespaceAddHost adds a host to a namespace (makes it accessible to the host).
func (gw *GatewayRpcClient) NamespaceAddHost(
	ctx context.Context,
	subsystemNQN, hostNQN string,
	namespaceID uint32,
) error {
	log.DebugLog(ctx, "Adding host %s access to namespace %d in subsystem %s", hostNQN, namespaceID, subsystemNQN)

	req := &pb.NamespaceAddHostReq{
		SubsystemNqn: subsystemNQN,
		HostNqn:      hostNQN,
		Nsid:         namespaceID,
	}

	status, err := gw.client.NamespaceAddHost(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to add host %s access to namespace %d: %w", hostNQN, namespaceID, err)
	}
	if status.GetStatus() != 0 {
		return fmt.Errorf("gateway NamespaceAddHost returned error for host %s and namespace %d (status=%d): %s",
			hostNQN, namespaceID, status.GetStatus(), status.GetErrorMessage())
	}
	log.DebugLog(ctx, "Host %s access added successfully to namespace %d", hostNQN, namespaceID)

	return nil
}

// NamespaceRemoveHost removes a host from a namespace (makes it inaccessible to the host).
func (gw *GatewayRpcClient) NamespaceRemoveHost(
	ctx context.Context,
	subsystemNQN, hostNQN string,
	namespaceID uint32,
) error {
	log.DebugLog(ctx, "Removing host %s access to namespace %d in subsystem %s", hostNQN, namespaceID, subsystemNQN)

	req := &pb.NamespaceDeleteHostReq{
		SubsystemNqn: subsystemNQN,
		HostNqn:      hostNQN,
		Nsid:         namespaceID,
	}

	status, err := gw.client.NamespaceDeleteHost(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to remove host access to namespace %d: %w", namespaceID, err)
	}
	if status.GetStatus() != 0 {
		// If the host access does not exist, the gateway returns ENODEV.
		// We can treat this as success because the desired state is that the host
		// does not have access to the namespace.
		if status.GetStatus() == int32(syscall.ENODEV) {
			log.DebugLog(ctx, "Host access for host %s to namespace %d is already absent", hostNQN, namespaceID)

			return nil
		}

		return fmt.Errorf("gateway NamespaceDeleteHost returned error (status=%d): %s",
			status.GetStatus(), status.GetErrorMessage())
	}
	log.DebugLog(ctx, "Host access removed successfully from namespace %d", namespaceID)

	return nil
}

// NamespaceChangeAutoVisibility changes the auto visibility setting of a namespace.
// If this setting is true, the namespace will be automatically visible to
// all hosts that have access to the subsystem where it resides.
// If this setting is false, the namespace will not be visible to any host until it is manually made visible
// via NamespaceAddHost.
//
// (prerequisite: the host also needs to be added to the subsystem OR the subsystem open to any host).
func (gw *GatewayRpcClient) NamespaceChangeAutoVisibility(
	ctx context.Context,
	subsystemNQN string,
	namespaceID uint32,
	autoVisibility bool,
) error {
	log.DebugLog(ctx, "Changing auto visibility of namespace %d in subsystem %s to %t",
		namespaceID, subsystemNQN, autoVisibility)

	req := &pb.NamespaceChangeVisibilityReq{
		SubsystemNqn: subsystemNQN,
		Nsid:         namespaceID,
		AutoVisible:  autoVisibility,
	}

	status, err := gw.client.NamespaceChangeVisibility(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to change auto visibility of namespace %d in subsystem %s to %t: %w",
			namespaceID, subsystemNQN, autoVisibility, err)
	}
	if status.GetStatus() != 0 {
		return fmt.Errorf("gateway NamespaceChangeVisibility returned error"+
			" for namespace %d in subsystem %s with autoVisibility=%t (status=%d): %s",
			namespaceID, subsystemNQN, autoVisibility, status.GetStatus(), status.GetErrorMessage())
	}
	log.DebugLog(ctx, "Auto visibility changed successfully for namespace %d in subsystem %s", namespaceID, subsystemNQN)

	return nil
}

// SetQoSLimitsForNamespace sets QoS limits on a namespace.
func (gw *GatewayRpcClient) SetQoSLimitsForNamespace(
	ctx context.Context,
	subsystemNQN string,
	namespaceID uint32,
	qos NVMeoFQosVolume,
) error {
	log.DebugLog(ctx, "Setting QoS limits on namespace %d in subsystem %s", namespaceID, subsystemNQN)

	req := &pb.NamespaceSetQosReq{
		SubsystemNqn:      subsystemNQN,
		Nsid:              namespaceID,
		RwIosPerSecond:    qos.RwIosPerSecond,
		RwMbytesPerSecond: qos.RwMbytesPerSecond,
		RMbytesPerSecond:  qos.RMbytesPerSecond,
		WMbytesPerSecond:  qos.WMbytesPerSecond,
	}

	status, err := gw.client.NamespaceSetQosLimits(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to set QoS limits on namespace %d: %w", namespaceID, err)
	}

	if status.GetStatus() == 0 {
		log.DebugLog(ctx, "QoS limits set successfully on namespace %d", namespaceID)

		return nil
	}

	if status.GetStatus() == int32(syscall.EEXIST) { // EEXIST
		return fmt.Errorf("%w: %s", nvmeoferrors.ErrRbdQoSExists, status.GetErrorMessage())
	}

	return fmt.Errorf("gateway SetNamespaceQos returned error (status=%d): %s",
		status.GetStatus(), status.GetErrorMessage())
}

// GetUUIDBySubsystemAndNameSpaceID get the uuid of namespace by given subsystem and ns-id.
func (gw *GatewayRpcClient) GetUUIDBySubsystemAndNameSpaceID(
	ctx context.Context,
	subsystemNQN string,
	namespaceID uint32,
) (string, error) {
	req := &pb.ListNamespacesReq{
		Subsystem: subsystemNQN,
		Nsid:      &namespaceID,
	}
	resp, err := gw.client.ListNamespaces(ctx, req)
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", fmt.Errorf("received nil response from subsystem %s nsid %d", subsystemNQN, namespaceID)
	}

	// The gateway reports a missing subsystem as a generic SPDK error and passes
	// the SPDK JSON-RPC code through, not an errno, so a non-zero status is not
	// enough to tell "subsystem is gone" from a real gateway failure. Confirm
	// with the subsystem list instead of matching the code.
	if resp.GetStatus() != 0 {
		exists, existsErr := gw.SubsystemExists(ctx, subsystemNQN)
		if existsErr == nil && !exists {
			return "", fmt.Errorf("%w: subsystem %s not found: %s",
				nvmeoferrors.ErrNamespaceNotFound, subsystemNQN, resp.GetErrorMessage())
		}

		return "", fmt.Errorf("failed to list namespace %d in subsystem %s (status=%d): %s",
			namespaceID, subsystemNQN, resp.GetStatus(), resp.GetErrorMessage())
	}

	for _, ns := range resp.GetNamespaces() {
		if ns.GetNsid() == namespaceID {
			return ns.GetUuid(), nil
		}
	}

	return "", fmt.Errorf("%w: namespace with nsid %d not found in subsystem %s",
		nvmeoferrors.ErrNamespaceNotFound, namespaceID, subsystemNQN)
}

// CreateSubsystem creates an NVMe-oF subsystem on the gateway.
func (gw *GatewayRpcClient) CreateSubsystem(ctx context.Context, subsystemNQN, networkMask string) error {
	log.DebugLog(ctx, "Creating NVMe subsystem: %s on gateway %s",
		subsystemNQN, gw.config)

	serialNumber, err := gw.generateSerialNumber()
	if err != nil {
		return fmt.Errorf("failed to generate serial number: %w", err)
	}

	req := &pb.CreateSubsystemReq{
		SubsystemNqn:  subsystemNQN,
		SerialNumber:  serialNumber,     // Generate serial from NQN
		EnableHa:      true,             // Enable HA (seems to be expected always true)
		NoGroupAppend: proto.Bool(true), // Do not append gateway group name to the NQN
		// MaxNamespaces: nil,   // Use gateway default
		// DhchapKey: nil,       // No authentication
		// KeyEncrypted: nil,    // No encryption
	}
	// TODO: Due to there is no official NVMe-oF releaser with AutoListener feature
	// proto file was changed lately and make networkMask to be list of string.
	// for now CreateSubsystem will support only one network mask.
	listNetworkMask := []string{}
	if networkMask != "" {
		listNetworkMask = append(listNetworkMask, networkMask)
		req.NetworkMask = listNetworkMask
	}
	status, err := gw.client.CreateSubsystem(ctx, req)
	switch {
	case err != nil:
		return fmt.Errorf("failed to create subsystem %s: %w", subsystemNQN, err)
	case status.GetStatus() == int32(syscall.EEXIST):
		// subsystem was already created
		log.DebugLog(ctx, "Subsystem %s already exists", subsystemNQN)

		return nil
	case status.GetStatus() != 0:
		return fmt.Errorf("gateway CreateSubsystem returned error: %s", status.GetErrorMessage())
	}

	log.DebugLog(ctx, "Subsystem created successfully: %s", status.GetNqn())

	return nil
}

// DeleteSubsystem deletes an NVMe-oF subsystem.
func (gw *GatewayRpcClient) DeleteSubsystem(ctx context.Context, subsystemNQN string) error {
	log.DebugLog(ctx, "Deleting NVMe subsystem: %s", subsystemNQN)

	req := &pb.DeleteSubsystemReq{
		SubsystemNqn: subsystemNQN,
	}

	status, err := gw.client.DeleteSubsystem(ctx, req)
	switch {
	case err != nil:
		return fmt.Errorf("failed to delete subsystem %s: %w", subsystemNQN, err)
	case status.GetStatus() == int32(syscall.ENOENT):
		log.DebugLog(ctx, "Subsystem %s already deleted (not found)", subsystemNQN)

		return nil
	case status.GetStatus() == int32(syscall.EBUSY):
		log.DebugLog(ctx, "subsystem %s has namespaces and cannot be deleted: %s", subsystemNQN, status.GetErrorMessage())

		return fmt.Errorf("%w: %s", nvmeoferrors.ErrSubsystemHasNamespaces, status.GetErrorMessage())
	case status.GetStatus() != 0:
		return fmt.Errorf("gateway DeleteSubsystem returned error: %s", status.GetErrorMessage())
	}

	log.DebugLog(ctx, "Subsystem deleted successfully: %s", subsystemNQN)

	return nil
}

// SubsystemExists reports whether the gateway has the subsystem. It asks the
// gateway for that one subsystem: listing all of them makes the gateway dump
// every subsystem and namespace from SPDK.
func (gw *GatewayRpcClient) SubsystemExists(ctx context.Context, subsystemNQN string) (bool, error) {
	log.DebugLog(ctx, "Checking if subsystem %s exists on gateway %s", subsystemNQN, gw.config)

	req := &pb.ListSubsystemsReq{
		SubsystemNqn: &subsystemNQN,
	}
	resp, err := gw.client.ListSubsystems(ctx, req)
	if err != nil {
		return false, fmt.Errorf("failed to list subsystems: %w", err)
	}
	// The gateway answers ENOENT for a subsystem it does not have.
	if resp.GetStatus() == int32(syscall.ENOENT) {
		log.DebugLog(ctx, "Subsystem %s does not exist", subsystemNQN)

		return false, nil
	}
	if resp.GetStatus() != 0 {
		return false, fmt.Errorf("gateway ListSubsystems returned error (status=%d): %s",
			resp.GetStatus(), resp.GetErrorMessage())
	}

	for _, sub := range resp.GetSubsystems() {
		if sub.GetNqn() == subsystemNQN {
			log.DebugLog(ctx, "Subsystem %s exists", subsystemNQN)

			return true, nil
		}
	}
	log.DebugLog(ctx, "Subsystem %s does not exist", subsystemNQN)

	return false, nil
}

// AddHost adds a host to a subsystem (allows access).
func (gw *GatewayRpcClient) AddHost(ctx context.Context, subsystemNQN, hostNQN string, dhchapKeys DHCHAPKeys) error {
	log.DebugLog(ctx, "Adding host %s to subsystem %s on gateway %s",
		hostNQN, subsystemNQN, gw.config)

	// TODO: if GW deployed with encryption=True it means KeyEncrypted and CtrlrKeyEncrypted
	// should be set to true as well.
	req := &pb.AddHostReq{
		SubsystemNqn: subsystemNQN,
		HostNqn:      hostNQN,
		// Psk: nil,          // No pre-shared key
		// DhchapKey: nil,    // No DH-CHAP authentication
		// PskEncrypted: nil, // No PSK encryption
		// KeyEncrypted: nil, // No key encryption
		// CtrlrKeyEncrypted: nil, // No controller key encryption
	}

	// Add DH-CHAP key if provided
	if dhchapKeys.HostKey != "" {
		req.DhchapKey = &dhchapKeys.HostKey
	}

	if dhchapKeys.SubsystemKey != "" {
		req.DhchapCtrlrKey = &dhchapKeys.SubsystemKey
	}
	resp, err := gw.client.AddHost(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to add host %s to subsystem %s: %w", hostNQN, subsystemNQN, err)
	}
	if resp.GetStatus() == 0 {
		log.DebugLog(ctx, "Host added successfully: %s to subsystem %s", hostNQN, subsystemNQN)

		return nil
	}
	if resp.GetStatus() == int32(syscall.EEXIST) { // EEXIST
		log.DebugLog(ctx, "Host %s already added to subsystem %s", hostNQN, subsystemNQN)

		return nil // Host already added, no error
	}

	return fmt.Errorf("gateway AddHost returned error (status=%d): %s", resp.GetStatus(), resp.GetErrorMessage())
}

func (gw *GatewayRpcClient) CreateListener(ctx context.Context, subsystemNQN string, listenerInfo ListenerDetails,
) error {
	log.DebugLog(ctx, "Adding listener %s to subsystem %s", listenerInfo.Address, subsystemNQN)
	addressFamily, err := listenerInfo.addressFamily()
	if err != nil {
		return err
	}
	req := &pb.CreateListenerReq{
		Nqn:      subsystemNQN,
		HostName: listenerInfo.Hostname,
		Traddr:   listenerInfo.Address,
		Trsvcid:  &listenerInfo.Port,
		Adrfam:   &addressFamily,
		// Secure  // false, // Assuming no security for now   // TODO - make it configurable?
		// VerifyHostName // false, // Assuming no hostname verification for now // TODO - make it configurable
	}

	resp, err := gw.client.CreateListener(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to add listener %s to subsystem %s: %w", listenerInfo.Address, subsystemNQN, err)
	}
	switch resp.GetStatus() {
	case int32(syscall.EEXIST):
		log.DebugLog(ctx, "Listener %s already created for subsystem %s", listenerInfo.Address, subsystemNQN)

		return nil // Listener already created, no error
	case int32(syscall.EREMOTE): // Handle the stashed listener case
		log.DebugLog(ctx, "Listener %s stashed for subsystem %s (will be active when %s gateway comes up)",
			listenerInfo.Address, subsystemNQN, listenerInfo.Hostname)

		return nil // Treat as success
	case 0:
		// break
	default: // resp.GetStatus() != 0
		return fmt.Errorf("gateway AddListener returned error (status=%d): %s", resp.GetStatus(), resp.GetErrorMessage())
	}
	log.DebugLog(ctx, "Listener added successfully: %s to subsystem %s", listenerInfo.Address, subsystemNQN)

	return nil
}

// DeleteListener removes a listener from a subsystem.
func (gw *GatewayRpcClient) DeleteListener(ctx context.Context, subsystemNQN string, listenerInfo ListenerDetails,
) error {
	log.DebugLog(ctx, "Deleting listener %s from subsystem %s", listenerInfo.Address, subsystemNQN)
	addressFamily, err := listenerInfo.addressFamily()
	if err != nil {
		return err
	}
	// Add this because without this, the gw return
	// "Can't verify there are no active connections for this address" instead of "Listener not found"
	force := true
	req := &pb.DeleteListenerReq{
		Nqn:      subsystemNQN,
		HostName: listenerInfo.Hostname,
		Traddr:   listenerInfo.Address,
		Trsvcid:  &listenerInfo.Port,
		Adrfam:   &addressFamily,
		Force:    &force,
	}

	resp, err := gw.client.DeleteListener(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to delete listener %s from subsystem %s: %w", listenerInfo.Address, subsystemNQN, err)
	}
	if resp.GetStatus() == 0 {
		log.DebugLog(ctx, "Listener deleted successfully: %s from subsystem %s", listenerInfo.Address, subsystemNQN)

		return nil
	}
	if resp.GetStatus() == int32(syscall.ENOENT) { // ENOENT
		log.DebugLog(ctx, "Listener %s already deleted from subsystem %s (not found)", listenerInfo.Address, subsystemNQN)

		return nil // Listener already deleted, no error
	}

	return fmt.Errorf("gateway DeleteListener returned error (status=%d): %s", resp.GetStatus(), resp.GetErrorMessage())
}

// RemoveHost removes a host from a subsystem.
func (gw *GatewayRpcClient) RemoveHost(ctx context.Context, subsystemNQN, hostNQN string) error {
	log.DebugLog(ctx, "Removing host %s from subsystem %s", hostNQN, subsystemNQN)

	req := &pb.RemoveHostReq{
		SubsystemNqn: subsystemNQN,
		HostNqn:      hostNQN,
	}

	resp, err := gw.client.RemoveHost(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to remove host %s from subsystem %s: %w", hostNQN, subsystemNQN, err)
	}
	switch resp.GetStatus() {
	case 0:
		log.DebugLog(ctx, "Host %s removed successfully from subsystem %s", hostNQN, subsystemNQN)

		return nil
	case int32(syscall.EBUSY):
		// we check there is no more namespace in the subsystem before we remove the host.
		// so we dont care if there are still open connections with this host to subsystem,
		//  because there is no more namespace to access.
		log.DebugLog(ctx, "All ok, There are still open connections with this host %s to subsystem %s",
			hostNQN, subsystemNQN)

		// Host still has open connections, but we never run nvme disconnect,
		//  so we can treat this as success for our use case
		return nil
	case int32(syscall.ENOENT):
		log.DebugLog(ctx, "Host %s already removed from subsystem %s (not found)", hostNQN, subsystemNQN)

		return nil // Host already removed, no error
	default:
		return fmt.Errorf("gateway RemoveHost returned error (status=%d): %s", resp.GetStatus(), resp.GetErrorMessage())
	}
}

// ListHosts lists all hosts in a subsystem.
// Returns a slice of host NQNs that have access to the subsystem.
func (gw *GatewayRpcClient) ListHosts(ctx context.Context, subsystemNQN string) ([]string, error) {
	log.DebugLog(ctx, "Listing hosts in subsystem %s", subsystemNQN)

	req := &pb.ListHostsReq{
		Subsystem: subsystemNQN,
	}

	resp, err := gw.client.ListHosts(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to list hosts in subsystem %s: %w", subsystemNQN, err)
	}
	if resp.GetStatus() != 0 {
		return nil, fmt.Errorf("gateway ListHosts returned error (status=%d): %s",
			resp.GetStatus(), resp.GetErrorMessage())
	}

	// Extract host NQNs from response
	hosts := make([]string, 0, len(resp.GetHosts()))
	for _, host := range resp.GetHosts() {
		hosts = append(hosts, host.GetNqn())
	}

	log.DebugLog(ctx, "Listed %d hosts in subsystem %s", len(hosts), subsystemNQN)

	return hosts, nil
}

// UpdateHostsForSubsystem reconciles the hosts in a subsystem to match the desired list.
// It lists current hosts, then adds/removes hosts to ensure the subsystem has exactly
// the hosts specified in desiredHosts.
func (gw *GatewayRpcClient) UpdateHostsForSubsystem(
	ctx context.Context,
	subsystemNQN string,
	desiredHosts []string,
) error {
	currentHosts, err := gw.ListHosts(ctx, subsystemNQN)
	if err != nil {
		return fmt.Errorf("failed to list current hosts: %w", err)
	}

	log.DebugLog(ctx, "Host reconciliation for subsystem %s: current=%v, desired=%v",
		subsystemNQN, currentHosts, desiredHosts)

	for _, host := range currentHosts {
		if !slices.Contains(desiredHosts, host) {
			log.DebugLog(ctx, "Removing host %s from subsystem %s", host, subsystemNQN)
			if err := gw.RemoveHost(ctx, subsystemNQN, host); err != nil {
				return fmt.Errorf("failed to remove host %s: %w", host, err)
			}
		}
	}

	for _, host := range desiredHosts {
		if !slices.Contains(currentHosts, host) {
			log.DebugLog(ctx, "Adding host %s to subsystem %s", host, subsystemNQN)
			// Note: AddHost requires DHCHAPKeys, but for now we pass empty keys
			// TODO: Support DH-CHAP keys if needed for host updates
			if err := gw.AddHost(ctx, subsystemNQN, host, DHCHAPKeys{}); err != nil {
				return fmt.Errorf("failed to add host %s: %w", host, err)
			}
		}
	}

	return nil
}

// List namespaces in a subsystem.
func (gw *GatewayRpcClient) ListNamespaces(ctx context.Context, subsystemNQN string) (*pb.NamespacesInfo, error) {
	log.DebugLog(ctx, "Listing namespaces in subsystem %s", subsystemNQN)

	req := &pb.ListNamespacesReq{
		Subsystem: subsystemNQN,
	}

	resp, err := gw.client.ListNamespaces(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to list namespaces in subsystem %s: %w", subsystemNQN, err)
	}
	if resp.GetStatus() != 0 {
		return nil, fmt.Errorf("gateway ListNamespaces returned error: %s", resp.GetErrorMessage())
	}

	log.DebugLog(ctx, "Listed namespaces in subsystem %s successfully", subsystemNQN)

	return resp, nil
}

// List listeners in a subsystem.
func (gw *GatewayRpcClient) ListListeners(ctx context.Context, subsystemNQN string) (*pb.ListenersInfo, error) {
	log.DebugLog(ctx, "Listing listeners in subsystem %s", subsystemNQN)

	req := &pb.ListListenersReq{
		Subsystem: subsystemNQN,
	}

	resp, err := gw.client.ListListeners(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to list listeners in subsystem %s: %w", subsystemNQN, err)
	}
	if resp.GetStatus() != 0 {
		return nil, fmt.Errorf("gateway ListListeners returned error: %s", resp.GetErrorMessage())
	}

	log.DebugLog(ctx, "Listed listeners in subsystem %s successfully", subsystemNQN)

	return resp, nil
}

// ConvertListenersFromProto converts protobuf ListenerInfo to internal ListenerDetails format.
func ConvertListenersFromProto(protoListeners []*pb.ListenerInfo) []ListenerDetails {
	listeners := make([]ListenerDetails, 0, len(protoListeners))
	for _, l := range protoListeners {
		listeners = append(listeners, ListenerDetails{
			GatewayAddress: GatewayAddress{
				Address: l.GetTraddr(),
				Port:    l.GetTrsvcid(),
			},
			Hostname:      l.GetHostName(),
			AddressFamily: l.GetAdrfam().String(),
		})
	}

	return listeners
}

// Connect to Gateway gRPC server.
func (c *GatewayRpcClient) connect() error {
	// Create connection using new gRPC API
	conn, err := grpc.NewClient(c.config.String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return fmt.Errorf("failed to create Gateway gRPC client: %w", err)
	}
	c.conn = conn
	c.client = pb.NewGatewayClient(conn)

	return nil
}

// TODO- maybe move to util-nvmeof package?
func (c *GatewayRpcClient) generateSerialNumber() (string, error) {
	n, err := rand.Int(rand.Reader, c.maxSerial)
	if err != nil {
		return "", fmt.Errorf("failed to generate random serial: %w", err)
	}

	serial := n.Int64() + RandomNumberOffset

	return fmt.Sprintf("Ceph%d", serial), nil
}

// findExistingNamespace searches for a namespace matching the given pool and image names
// Returns the NSID if found, or an error if not found or on failure.
func (gw *GatewayRpcClient) findExistingNamespace(
	ctx context.Context,
	subsystemNQN,
	poolName,
	imageName string,
) (uint32, error) {
	r, err := gw.client.ListNamespaces(ctx, &pb.ListNamespacesReq{Subsystem: subsystemNQN})
	if err != nil {
		return 0, fmt.Errorf("failed to get namespaces in subsystem %s: %w", subsystemNQN, err)
	}

	if r.GetStatus() != 0 {
		return 0, fmt.Errorf("could not get namespaces in subsystem %s (status=%d): %s",
			subsystemNQN, r.GetStatus(), r.GetErrorMessage())
	}

	if len(r.GetNamespaces()) == 0 {
		return 0, fmt.Errorf("no existing namespaces in subsystem %s", subsystemNQN)
	}

	for _, ns := range r.GetNamespaces() {
		if ns.GetRbdPoolName() == poolName && ns.GetRbdImageName() == imageName {
			return ns.GetNsid(), nil
		}
	}

	return 0, fmt.Errorf("could not find existing namespace for %s/%s in subsystem %s",
		poolName, imageName, subsystemNQN)
}
