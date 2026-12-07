package gateway

import (
	"errors"
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"samuelemusiani/sasso/router/config"
)

type LinuxGateway struct {
	Port          uint16
	Peers         []net.IP
	MTU           uint16
	LinkAliasCode string
}

func NewLinuxGateway() *LinuxGateway {
	return &LinuxGateway{}
}

func (lg *LinuxGateway) Init(c config.Gateway) error {
	if c.Linux.Port == 0 {
		return errors.New("linux gateway port cannot be 0")
	}

	lg.Port = c.Linux.Port

	if len(c.Linux.Peers) == 0 {
		return errors.New("linux gateway must have at least one peer")
	}

	for _, p := range c.Linux.Peers {
		ip := net.ParseIP(p)
		if ip == nil {
			return fmt.Errorf("failed to parse peer IP: %s", p)
		}

		lg.Peers = append(lg.Peers, ip)
	}

	if c.Linux.MTU == 0 {
		return errors.New("linux gateway MTU cannot be 0")
	}

	lg.MTU = c.Linux.MTU

	// This is used to identify the links created by sasso in the system.
	// The 'random' string is created with
	//  echo -n "managed iface" | base64
	lg.LinkAliasCode = "sasso-bWFuYWdlZCBpZmFjZQ"

	return nil
}

// routerAddr returns the address of the router on the link of a net: the
// router IP with the prefix length of the subnet.
func routerAddr(subnet, routerIP string) (*netlink.Addr, error) {
	_, ipNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return nil, fmt.Errorf("failed to parse subnet %s: %w", subnet, err)
	}

	ones, _ := ipNet.Mask.Size()

	addr, err := netlink.ParseAddr(fmt.Sprintf("%s/%d", routerIP, ones))
	if err != nil {
		return nil, fmt.Errorf("failed to parse router IP address %s: %w", routerIP, err)
	}

	return addr, nil
}

func (lg *LinuxGateway) NewInterface(vnet string, vnetID uint32, subnet, routerIP string) (*Interface, error) {
	ipAddr, err := routerAddr(subnet, routerIP)
	if err != nil {
		return nil, err
	}

	link := &netlink.Vxlan{
		LinkAttrs: netlink.LinkAttrs{
			MTU:  int(lg.MTU),
			Name: vnet,
			// Alias: lg.LinkAliasCode, // Setting Alias does not work here https://github.com/vishvananda/netlink/issues/902
		},
		VxlanId: int(vnetID),
		Port:    int(lg.Port),
	}

	err = netlink.LinkAdd(link)
	if err != nil {
		return nil, fmt.Errorf("failed to create VxLAN interface: %w", err)
	}

	// We need to set the alias after creating the link
	err = netlink.LinkSetAlias(link, lg.LinkAliasCode)
	if err != nil {
		return nil, fmt.Errorf("failed to set link alias to link %s: %w", link.Name, err)
	}

	err = netlink.AddrAdd(link, ipAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to add IP address %s to network interface %s on router: %w", ipAddr, link.Name, err)
	}

	err = netlink.LinkSetUp(link)
	if err != nil {
		return nil, fmt.Errorf("failed to set link up: %w", err)
	}

	for _, p := range lg.Peers {
		err = netlink.NeighAppend(&netlink.Neigh{
			LinkIndex:    link.Index,
			IP:           p,
			HardwareAddr: make(net.HardwareAddr, 6),
			Flags:        netlink.NTF_SELF,
			State:        netlink.NUD_PERMANENT,
			Family:       unix.AF_BRIDGE,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to add neighbor for peer %s on link %s: %w", p.String(), link.Name, err)
		}
	}

	return &Interface{
		LocalID: uint(link.Index),
		VNet:    vnet,
		VNetID:  vnetID,

		Subnet:   subnet,
		RouterIP: routerIP,

		FirewallInterfaceName: link.Name,
	}, nil
}

func (*LinuxGateway) RemoveInterface(localID uint) error {
	err := netlink.LinkDel(&netlink.Vxlan{LinkAttrs: netlink.LinkAttrs{Index: int(localID)}})
	if err != nil && !errors.Is(err, unix.ENODEV) {
		return fmt.Errorf("failed to delete VxLAN interface with index %d: %w", localID, err)
	}

	return nil
}

// VerifyInterface returns True if interface is verified, false otherwise.
// "Verified" means that the link with index iface.LocalID exists, is a VXLAN
// with the name and VXLAN ID of iface and has, as its only IPv4 address, the
// router IP of iface with the prefix length of its subnet.
func (*LinuxGateway) VerifyInterface(iface *Interface) (bool, error) {
	link, err := netlink.LinkByIndex(int(iface.LocalID))

	// not present, inconsistent
	if _, ok := errors.AsType[netlink.LinkNotFoundError](err); ok {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to get link by index %d: %w", iface.LocalID, err)
	}

	// not a vxlan, inconsistent
	if link.Type() != "vxlan" {
		return false, nil
	}

	vxlanlink, ok := link.(*netlink.Vxlan)
	if !ok {
		return false, nil
	}

	// other  consistancy checks
	if (vxlanlink.Name != iface.VNet) ||
		(vxlanlink.VxlanId != int(iface.VNetID)) {
		return false, nil
	}

	wantAddr, err := routerAddr(iface.Subnet, iface.RouterIP)
	if err != nil {
		return false, err
	}

	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return false, fmt.Errorf("failed to get addresses of link %s: %w", vxlanlink.Name, err)
	}

	// consistent only if the router address is the only IPv4 address on the link
	return len(addrs) == 1 && addrs[0].Equal(*wantAddr), nil
}

func (lg *LinuxGateway) GetAllInterfaces() ([]*Interface, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("failed to list network interfaces: %w", err)
	}

	var ifaces []*Interface

	for _, link := range links {
		if link.Attrs().Alias == lg.LinkAliasCode {
			vxlanLink, ok := link.(*netlink.Vxlan)
			if !ok {
				logger.Error("Failed to cast link to vxlan", "linkName", link.Attrs().Name)

				continue
			}

			addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
			if err != nil {
				logger.Error("Failed to get addresses for link", "error", err, "linkName", link.Attrs().Name)

				continue
			}

			if len(addrs) == 0 {
				logger.Error("No addresses found for link", "linkName", link.Attrs().Name)

				continue
			}

			// NewInterface adds only one address, the router IP
			subnet := net.IPNet{IP: addrs[0].IP.Mask(addrs[0].Mask), Mask: addrs[0].Mask}

			iface := &Interface{
				LocalID:               uint(link.Attrs().Index),
				VNet:                  link.Attrs().Name,
				VNetID:                uint32(vxlanLink.VxlanId),
				Subnet:                subnet.String(),
				RouterIP:              addrs[0].IP.String(),
				FirewallInterfaceName: link.Attrs().Name,
			}
			ifaces = append(ifaces, iface)
		}
	}

	return ifaces, nil
}
