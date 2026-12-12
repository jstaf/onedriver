package fs

// Extended attributes are how other programs talk to a running mount:
//
//   user.onedriver.pinned  write "1" to keep a file or folder offline, "0" to stop
//   user.onedriver.status  how much of the item is available offline (read only)

import (
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"
)

const (
	// XattrPinned is the attribute that controls offline availability
	XattrPinned = "user.onedriver.pinned"
	// XattrStatus is the attribute that reports offline availability
	XattrStatus = "user.onedriver.status"
)

func copyXattr(value []byte, dest []byte) (uint32, fuse.Status) {
	size := uint32(len(value))
	if len(dest) < len(value) {
		// the caller is asking how big a buffer it needs
		return size, fuse.Status(syscall.ERANGE)
	}
	copy(dest, value)
	return size, fuse.OK
}

// GetXAttr reads an extended attribute.
func (f *Filesystem) GetXAttr(cancel <-chan struct{}, in *fuse.InHeader, attr string, dest []byte) (uint32, fuse.Status) {
	if attr != XattrPinned && attr != XattrStatus {
		return 0, fuse.ENOATTR
	}
	inode := f.GetNodeID(in.NodeId)
	if inode == nil {
		return 0, fuse.ENOENT
	}
	if attr == XattrStatus {
		return copyXattr([]byte(f.PinStatus(inode)), dest)
	}
	if f.pinSource(inode) != "" {
		return copyXattr([]byte("1"), dest)
	}
	return copyXattr([]byte("0"), dest)
}

// ListXAttr lists the extended attributes of an item.
func (f *Filesystem) ListXAttr(cancel <-chan struct{}, in *fuse.InHeader, dest []byte) (uint32, fuse.Status) {
	// Not advertised, so that "cp -a" and friends do not try to copy them.
	return 0, fuse.OK
}

// SetXAttr pins or unpins an item.
func (f *Filesystem) SetXAttr(cancel <-chan struct{}, in *fuse.SetXAttrIn, attr string, data []byte) fuse.Status {
	if attr != XattrPinned {
		return fuse.Status(syscall.ENOTSUP)
	}
	inode := f.GetNodeID(in.NodeId)
	if inode == nil {
		return fuse.ENOENT
	}
	id := inode.ID()

	switch string(data) {
	case "1":
		if err := f.Pin(id); err != nil {
			return fuse.EIO
		}
	case "0":
		if source := f.pinSource(inode); source != "" && source != id {
			// a parent folder is pinned, unpin that instead
			return fuse.Status(syscall.EBUSY)
		}
		if err := f.Unpin(id); err != nil {
			return fuse.EIO
		}
	default:
		return fuse.EINVAL
	}
	return fuse.OK
}

// RemoveXAttr unpins an item.
func (f *Filesystem) RemoveXAttr(cancel <-chan struct{}, in *fuse.InHeader, attr string) fuse.Status {
	if attr != XattrPinned {
		return fuse.ENOATTR
	}
	inode := f.GetNodeID(in.NodeId)
	if inode == nil {
		return fuse.ENOENT
	}
	if err := f.Unpin(inode.ID()); err != nil {
		return fuse.EIO
	}
	return fuse.OK
}
