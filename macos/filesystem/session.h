#ifndef OKDISK_FSKIT_SESSION_H
#define OKDISK_FSKIT_SESSION_H

/* Private helper -> FSKit v1 ABI. Use a security-scoped FSPathURLResource,
 * not an HTTP URL or a mount option that carries endpoint or selection data.
 * The CLI source is the canonical absolute path of <uuid>.okdisk-session
 * in the caller's private (0700) state directory. Create with O_EXCL and
 * mode 0600, zero-initialize the entire record, fill it, close it before
 * invoking mount, and keep it private until unmount. The filename is a
 * fresh lowercase UUID (v4), not the remote directory ID or a secret.
 * Proposed attach for the signed, enabled read-only prototype:
 * /sbin/mount -F -r -t okdisk -o nosuid,nodev,noasync SESSION_PATH MOUNTPOINT
 * Use argv, not shell interpolation. Live FSKit delivery is not yet verified.
 * The eventual readiness check must use the kernel's mount record and
 * confirmed volume I/O, not success from this reader or PlugInKit. */
#define OKDISK_FSKIT_TYPE "okdisk"
#define OKDISK_FSKIT_SUFFIX ".okdisk-session"
#define OKDISK_FSKIT_MAGIC "OKDisk-FSKit-session-v1"

struct okdisk_fskit_record {
    char magic[sizeof(OKDISK_FSKIT_MAGIC)];
    char host[46], port[6], directory_id[33], remote_root[1025], volume_name[72];
};

/* Caller must obtain and start access to the URL's security scope before
 * supplying its file-system representation. The reader accepts only a
 * singly-linked, 0600 regular file owned by the module's effective user;
 * no symlinks anywhere in the path. acquire != 0 takes an exclusive lease
 * until the caller closes the returned fd. Returns 0 or a positive errno;
 * neither an fd nor session data is returned on failure. */
int okdisk_fskit_session(const char *path, int acquire, int *fd,
                         struct okdisk_fskit_record *record, char uuid[37]);

#endif
