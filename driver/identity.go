package driver

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Version is the driver version reported by GetPluginInfo. Overridden at build
// time via -ldflags "-X github.com/pmalan/mikrotik-rose-csi/driver.Version=v1.2.3" (see the
// Dockerfile ARG VERSION and the Makefile release target); the default
// "dev" marks un-stamped builds so a release is always identifiable.
var Version = "dev"

type identityServer struct {
	csi.UnimplementedIdentityServer
	cfgs *ConfigHolder
}

func newIdentityServer(cfgs *ConfigHolder) *identityServer {
	return &identityServer{cfgs: cfgs}
}

func (s *identityServer) GetPluginInfo(ctx context.Context, req *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	logrus.WithField("version", Version).Debug("GetPluginInfo")
	return &csi.GetPluginInfoResponse{
		Name:          DriverName,
		VendorVersion: Version,
	}, nil
}

func (s *identityServer) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}

// GetPluginCapabilities reports CONTROLLER_SERVICE so sidecars like
// external-provisioner probe successfully. The driver has no node service
// capabilities to advertise beyond that; iSCSI login is done node-side.
func (s *identityServer) GetPluginCapabilities(ctx context.Context, req *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	logrus.Debug("GetPluginCapabilities")
	return &csi.GetPluginCapabilitiesResponse{
		Capabilities: []*csi.PluginCapability{
			{
				Type: &csi.PluginCapability_Service_{
					Service: &csi.PluginCapability_Service{
						Type: csi.PluginCapability_Service_CONTROLLER_SERVICE,
					},
				},
			},
		},
	}, nil
}
