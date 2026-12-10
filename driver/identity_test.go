package driver

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// TestGetPluginInfo pins the plugin identity reported to the CO: the driver
// name is the compiled-in constant and the version is the ldflags-overridable
// Version variable (see the -ldflags note in identity.go).
func TestGetPluginInfo(t *testing.T) {
	s := newIdentityServer(NewConfigHolder(&Config{}))
	resp, err := s.GetPluginInfo(context.Background(), &csi.GetPluginInfoRequest{})
	if err != nil {
		t.Fatalf("GetPluginInfo: %v", err)
	}
	if resp.GetName() != DriverName {
		t.Errorf("Name = %q, want %q", resp.GetName(), DriverName)
	}
	if resp.GetVendorVersion() != Version {
		t.Errorf("VendorVersion = %q, want %q", resp.GetVendorVersion(), Version)
	}
}

// TestProbeReady documents that Probe always reports ready: the driver has no
// health dependency it can probe from inside the plugin (the RouterOS SSH
// connection is dialed lazily per command).
func TestProbeReady(t *testing.T) {
	s := newIdentityServer(NewConfigHolder(&Config{}))
	resp, err := s.Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if !resp.GetReady().GetValue() {
		t.Error("Probe reported not ready")
	}
}

// TestGetPluginCapabilities pins the advertised plugin capability: the
// controller service only. Sidecars like external-provisioner gate on it;
// advertising anything else would make the CO expect RPCs the driver does
// not implement.
func TestGetPluginCapabilities(t *testing.T) {
	s := newIdentityServer(NewConfigHolder(&Config{}))
	resp, err := s.GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetPluginCapabilities: %v", err)
	}
	caps := resp.GetCapabilities()
	if len(caps) != 1 {
		t.Fatalf("capabilities = %d, want 1", len(caps))
	}
	svc := caps[0].GetService()
	if svc == nil {
		t.Fatalf("capability[0] is not a service capability: %v", caps[0])
	}
	if svc.GetType() != csi.PluginCapability_Service_CONTROLLER_SERVICE {
		t.Errorf("service capability = %v, want CONTROLLER_SERVICE", svc.GetType())
	}
}
