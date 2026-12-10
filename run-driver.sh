#!/bin/bash

# Simple script to demonstrate running the Mikrotik Rose CSI driver

echo "Starting Mikrotik Rose CSI Driver"

# Set environment variables (example values)
export MIKROTIK_HOST="10.0.1.1"
export MIKROTIK_USER="admin" 
export MIKROTIK_PASSWORD="your_password_here"
export MIKROTIK_STORAGE="storage"
export MIKROTIK_SUBVOL="k8s-vols"
export MIKROTIK_PREFIX="ocp"
export MIKROTIK_FS_TYPE="ext4"
# Transport: "ssh" (default) or "api" (plaintext RouterOS API on :8728).
export MIKROTIK_TRANSPORT="ssh"

echo "Configuration set:"
echo "  Host: $MIKROTIK_HOST"
echo "  User: $MIKROTIK_USER"
echo "  Storage: $MIKROTIK_STORAGE"
echo "  Subvolume: $MIKROTIK_SUBVOL"
echo "  Prefix: $MIKROTIK_PREFIX"
echo "  FSType: $MIKROTIK_FS_TYPE"
echo "  Transport: $MIKROTIK_TRANSPORT"

# Build the driver
echo "Building driver..."
go build -o mikrotik-rose-csi ./cmd/driver

if [ $? -eq 0 ]; then
    echo "Driver built successfully!"
    
    # Show available commands
    echo ""
    echo "Usage:"
    echo "  ./mikrotik-rose-csi controller   # Run as controller"
    echo "  ./mikrotik-rose-csi node         # Run as node"
else
    echo "Failed to build driver"
    exit 1
fi