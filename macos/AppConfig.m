#import "AppConfigInternal.h"
#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static const char *const kBackendFileName = "backend";

NSURL *ODHelpersURL(NSBundle *bundle) {
    return [[bundle.bundleURL URLByAppendingPathComponent:@"Contents" isDirectory:YES]
        URLByAppendingPathComponent:@"Helpers" isDirectory:YES];
}

NSString *ODBackendIdentifier(ODBackend backend) {
    switch (backend) {
        case ODBackendGo: return @"go";
        case ODBackendC:  return @"c";
    }
    return @"go";
}

NSString *ODBackendShortName(ODBackend backend) {
    switch (backend) {
        case ODBackendGo: return @"Go";
        case ODBackendC:  return @"C";
    }
    return @"Go";
}

NSString *ODBackendMenuTitle(ODBackend backend) {
    switch (backend) {
        case ODBackendGo: return @"Go (okdiskd)";
        case ODBackendC:  return @"C (okdisk-native)";
    }
    return @"Go (okdiskd)";
}

BOOL ODBackendFromIdentifier(NSString *identifier, ODBackend *outBackend) {
    NSString *trimmed = [identifier stringByTrimmingCharactersInSet:NSCharacterSet.whitespaceAndNewlineCharacterSet];
    if ([trimmed isEqualToString:@"go"]) {
        if (outBackend) *outBackend = ODBackendGo;
        return YES;
    }
    if ([trimmed isEqualToString:@"c"]) {
        if (outBackend) *outBackend = ODBackendC;
        return YES;
    }
    return NO;
}

static void setError(NSString **error, NSString *message) {
    if (error) *error = message;
}

static int openPrivateRoot(NSURL *root, BOOL createIfMissing, BOOL *notFound, NSString **error) {
    if (notFound) *notFound = NO;
    const char *path = root.fileSystemRepresentation;
    if (createIfMissing) {
        if (mkdir(path, 0700) < 0 && errno != EEXIST) {
            setError(error, [NSString stringWithFormat:@"Cannot create private state folder: %s", strerror(errno)]);
            return -1;
        }
    }
    int dir = open(path, O_RDONLY | O_CLOEXEC | O_DIRECTORY | O_NOFOLLOW);
    if (dir < 0) {
        if (!createIfMissing && errno == ENOENT) {
            if (notFound) *notFound = YES;
            return -1;
        }
        setError(error, @"State folder must be a real directory owned by you with mode 0700");
        return -1;
    }
    struct stat st;
    if (fstat(dir, &st) != 0 || st.st_uid != geteuid() || (st.st_mode & 0777) != 0700) {
        close(dir);
        setError(error, @"State folder must be a real directory owned by you with mode 0700");
        return -1;
    }
    return dir;
}

BOOL ODLoadPersistedBackend(NSURL *root, ODBackend *outBackend, BOOL *outFound, NSString **error) {
    if (outFound) *outFound = NO;
    BOOL missingRoot = NO;
    int dir = openPrivateRoot(root, NO, &missingRoot, error);
    if (dir < 0) return missingRoot;

    int fd = openat(dir, kBackendFileName, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) {
        int err = errno;
        close(dir);
        if (err == ENOENT) return YES;
        setError(error, @"Backend preference must be a regular file owned by you with mode 0600");
        return NO;
    }
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_uid != geteuid() ||
        (st.st_mode & 0777) != 0600 || st.st_nlink != 1) {
        close(fd);
        close(dir);
        setError(error, @"Backend preference must be a regular file owned by you with mode 0600");
        return NO;
    }
    if (st.st_size <= 0 || st.st_size > 64) {
        close(fd);
        close(dir);
        setError(error, @"Invalid backend preference file (expected 'go' or 'c')");
        return NO;
    }
    char buf[65];
    ssize_t total = 0;
    while (total < (ssize_t)sizeof(buf) - 1) {
        ssize_t n = read(fd, buf + total, sizeof(buf) - 1 - (size_t)total);
        if (n < 0 && errno == EINTR) continue;
        if (n < 0) {
            int err = errno;
            close(fd);
            close(dir);
            setError(error, [NSString stringWithFormat:@"Cannot read backend preference: %s", strerror(err)]);
            return NO;
        }
        if (n == 0) break;
        total += n;
    }
    close(fd);
    close(dir);
    buf[total] = '\0';
    NSString *value = [[NSString alloc] initWithBytes:buf length:(NSUInteger)total encoding:NSUTF8StringEncoding];
    ODBackend parsed = ODBackendGo;
    if (!value || !ODBackendFromIdentifier(value, &parsed)) {
        setError(error, @"Invalid backend preference file (expected 'go' or 'c')");
        return NO;
    }
    if (outBackend) *outBackend = parsed;
    if (outFound) *outFound = YES;
    return YES;
}

static BOOL checkExistingBackendFile(int dir, NSString **error) {
    struct stat st;
    if (fstatat(dir, kBackendFileName, &st, AT_SYMLINK_NOFOLLOW) != 0) {
        if (errno == ENOENT) return YES;
        setError(error, [NSString stringWithFormat:@"Cannot inspect backend preference: %s", strerror(errno)]);
        return NO;
    }
    if (!S_ISREG(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 0777) != 0600 || st.st_nlink != 1) {
        setError(error, @"Backend preference must be a regular file owned by you with mode 0600");
        return NO;
    }
    return YES;
}

BOOL ODCheckBackendPersistenceWritable(NSURL *root, NSString **error) {
    BOOL missingRoot = NO;
    int dir = openPrivateRoot(root, NO, &missingRoot, error);
    if (dir < 0) {
        if (!missingRoot) return NO;
        NSURL *parent = root.URLByDeletingLastPathComponent;
        if (!parent || access(parent.fileSystemRepresentation, W_OK | X_OK) != 0) {
            setError(error, [NSString stringWithFormat:@"Cannot create private state folder: %s", strerror(errno)]);
            return NO;
        }
        return YES;
    }
    BOOL ok = checkExistingBackendFile(dir, error);
    if (ok && access(root.fileSystemRepresentation, W_OK | X_OK) != 0) {
        setError(error, [NSString stringWithFormat:@"State folder is not writable: %s", strerror(errno)]);
        ok = NO;
    }
    close(dir);
    return ok;
}

BOOL ODSavePersistedBackend(NSURL *root, ODBackend backend, NSString **error) {
    int dir = openPrivateRoot(root, YES, NULL, error);
    if (dir < 0) return NO;
    if (!checkExistingBackendFile(dir, error)) {
        close(dir);
        return NO;
    }
    NSString *payload = [ODBackendIdentifier(backend) stringByAppendingString:@"\n"];
    const char *bytes = payload.UTF8String;
    size_t len = strlen(bytes);

    char tmpName[48];
    int fd = -1;
    for (int attempt = 0; attempt < 16; attempt++) {
        snprintf(tmpName, sizeof(tmpName), ".backend.tmp.%08x", arc4random());
        fd = openat(dir, tmpName, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0600);
        if (fd >= 0) break;
        if (errno != EEXIST) {
            int err = errno;
            close(dir);
            setError(error, [NSString stringWithFormat:@"Cannot save backend preference: %s", strerror(err)]);
            return NO;
        }
    }
    if (fd < 0) {
        close(dir);
        setError(error, @"Cannot save backend preference: temporary file collision");
        return NO;
    }
    size_t written = 0;
    while (written < len) {
        ssize_t n = write(fd, bytes + written, len - written);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) {
            int err = n < 0 ? errno : EIO;
            close(fd);
            unlinkat(dir, tmpName, 0);
            close(dir);
            setError(error, [NSString stringWithFormat:@"Cannot write backend preference: %s", strerror(err)]);
            return NO;
        }
        written += (size_t)n;
    }
    if (fsync(fd) != 0) {
        int err = errno;
        close(fd);
        unlinkat(dir, tmpName, 0);
        close(dir);
        setError(error, [NSString stringWithFormat:@"Cannot sync backend preference: %s", strerror(err)]);
        return NO;
    }
    if (close(fd) != 0) {
        int err = errno;
        unlinkat(dir, tmpName, 0);
        close(dir);
        setError(error, [NSString stringWithFormat:@"Cannot close backend preference: %s", strerror(err)]);
        return NO;
    }
    if (renameat(dir, tmpName, dir, kBackendFileName) != 0) {
        int err = errno;
        unlinkat(dir, tmpName, 0);
        close(dir);
        setError(error, [NSString stringWithFormat:@"Cannot replace backend preference: %s", strerror(err)]);
        return NO;
    }
    if (fsync(dir) != 0) {
        int err = errno;
        close(dir);
        setError(error, [NSString stringWithFormat:@"Cannot sync state folder: %s", strerror(err)]);
        return NO;
    }
    close(dir);
    return YES;
}

@implementation ODConfig {
    NSMutableDictionary<NSNumber *, NSArray<NSString *> *> *_commands;
}

- (instancetype)init {
    if ((self = [super init])) {
        _commands = [NSMutableDictionary dictionary];
    }
    return self;
}

- (void)setCommand:(NSArray<NSString *> *)command forBackend:(ODBackend)backend {
    if (!command) return;
    _commands[@(backend)] = [command copy];
}

- (BOOL)supportsBackend:(ODBackend)backend {
    ODBackendMask bit = (backend == ODBackendGo) ? ODBackendMaskGo : ODBackendMaskC;
    return (_availableBackends & bit) != 0 && _commands[@(backend)] != nil;
}

- (NSArray<NSString *> *)commandForBackend:(ODBackend)backend {
    return _commands[@(backend)];
}

+ (instancetype)parseArguments:(NSArray<NSString *> *)argv defaultPort:(uint16_t)port
               applicationName:(NSString *)name python:(NSString * __strong *)python error:(NSString **)error {
    ODConfig *c = [[self alloc] init];
    c->_port = port;
    for (NSUInteger i = 0; i < argv.count; i++) {
        NSString *flag = argv[i];
        if ([flag hasPrefix:@"-psn_"]) continue;  // older Launch Services process serial number
        NSString *value = i + 1 < argv.count ? argv[++i] : @"";
        if ([flag isEqualToString:@"--port"]) {
            int port = 0;
            NSScanner *scanner = [NSScanner scannerWithString:value];
            scanner.charactersToBeSkipped = nil;
            if ([scanner scanInt:&port] && scanner.isAtEnd && port >= 1 && port <= 65535) { c->_port = port; continue; }
        } else if ([flag isEqualToString:@"--state-root"] && [value hasPrefix:@"/"] && value.length > 1) {
            c->_root = [NSURL fileURLWithPath:value.stringByStandardizingPath isDirectory:YES];
            continue;
        } else if (python && [flag isEqualToString:@"--python"] && [value hasPrefix:@"/"]) {
            *python = value;
            continue;
        }
        *error = [NSString stringWithFormat:@"Invalid launch argument: %@", flag];
        return nil;
    }
    if (!c->_root) {
        NSURL *support = [NSFileManager.defaultManager URLsForDirectory:NSApplicationSupportDirectory inDomains:NSUserDomainMask].firstObject;
        if (!support) { *error = @"Cannot find Application Support"; return nil; }
        c->_root = [support URLByAppendingPathComponent:name isDirectory:YES];
    }
    return c;
}
@end
