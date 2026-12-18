#import "Launcher.h"
#import "AppConfig.h"
#include <arpa/inet.h>
#include <libproc.h>
#include <signal.h>
#include <sys/stat.h>
#include <unistd.h>

#define CHECK(pred, msg) do { if (!(pred)) [NSException raise:@"Check failed" format:@"%s:%d: %@", __FILE__, __LINE__, msg]; } while (0)

static NSMutableArray<ODLauncher *> *launchers;

static void pump(double sec) { [NSRunLoop.mainRunLoop runUntilDate:[NSDate dateWithTimeIntervalSinceNow:sec]]; }

static BOOL waitFor(double seconds, BOOL (^ready)(void)) {
    double until = NSProcessInfo.processInfo.systemUptime + seconds;
    do {
        if (ready()) return YES;
        pump(0.035);
    } while (NSProcessInfo.processInfo.systemUptime < until);
    return ready();
}

static uint16_t reservePort(int *fd) {
    *fd = socket(AF_INET, SOCK_STREAM, 0);
    int on = 1;
    struct sockaddr_in address = { .sin_len = sizeof(address), .sin_family = AF_INET,
        .sin_addr.s_addr = htonl(INADDR_LOOPBACK) };
    socklen_t n = sizeof(address);
    CHECK(*fd >= 0 && setsockopt(*fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof(on)) == 0 &&
          bind(*fd, (struct sockaddr *)&address, sizeof(address)) == 0 && listen(*fd, 4) == 0 &&
          getsockname(*fd, (struct sockaddr *)&address, &n) == 0, @"Reserve a loopback port");
    return ntohs(address.sin_port);
}

static uint16_t scratchPort(void) {
    int fd;
    uint16_t port = reservePort(&fd);
    close(fd);
    return port;
}

static ODLauncher *launcher(NSURL *root, uint16_t port, NSArray *command, double start, double stop) {
    ODLauncher *l = [[ODLauncher alloc] initWithRoot:root port:port command:command startGrace:start stopGrace:stop];
    [launchers addObject:l];
    return l;
}

static void phase(ODLauncher *l, ODPhase expected, double limit) {
    BOOL ok = waitFor(limit, ^BOOL{ return l.phase == expected; });
    if (!ok) {
        NSString *log = [NSString stringWithContentsOfURL:l.logURL encoding:NSUTF8StringEncoding error:NULL];
        fprintf(stderr, "Expected phase %ld; got %ld: %s\n%s\n", (long)expected, (long)l.phase,
                l.detail.UTF8String, log.UTF8String ?: "(no log)");
    }
    CHECK(ok, @"Unexpected lifecycle phase");
}

static void assertMode(NSURL *url, mode_t mode) {
    struct stat st;
    CHECK(stat(url.fileSystemRepresentation, &st) == 0 && (st.st_mode & 0777) == mode, url.path);
}

static NSString *processExecutablePath(pid_t pid) {
    char buf[PROC_PIDPATHINFO_MAXSIZE];
    int len = proc_pidpath(pid, buf, sizeof(buf));
    if (len <= 0) return nil;
    return [NSString stringWithUTF8String:buf];
}

static void testBundle(NSURL *scratch, NSString *role, ODConfigFactory makeConfig, uint16_t defaultPort) {
    NSURL *app = [scratch URLByAppendingPathComponent:[NSString stringWithFormat:@"Relocated Apps/OKDisk %@.app", role]];
    NSURL *root = [scratch URLByAppendingPathComponent:[role stringByAppendingString:@" State"]];
    NSBundle *bundle = [NSBundle bundleWithURL:app];
    NSString *error = nil;
    ODConfig *defaults = makeConfig(bundle, @[], &error);
    CHECK(defaults != nil && defaults.port == defaultPort, error ?: @"Default port");
    CHECK([defaults.root.lastPathComponent isEqualToString:[@"OKDisk " stringByAppendingString:role]], @"Private default root");
    CHECK([defaults.command.firstObject hasSuffix:@"/Contents/Helpers/okdisk-native"], @"Server config must launch bundled okdisk-native");
    NSBundle *emptyBundle = [NSBundle bundleWithURL:scratch];
    CHECK(makeConfig(emptyBundle, @[], &error) == nil && [error hasPrefix:@"Incomplete "],
          @"Missing packaged dependencies must fail cleanly");
    for (NSString *flag in @[@"--role", @"--dev", @"--prod"]) {
        CHECK(makeConfig(bundle, @[flag], &error) == nil && [error containsString:flag], @"Reject role/flavor switches");
    }
    ODConfig *pythonOverride = makeConfig(bundle, @[@"--python", @"/usr/bin/python3"], &error);
    CHECK(pythonOverride == nil, @"Server app does not accept a Python override");
    error = nil;
    int foreign;
    uint16_t port = reservePort(&foreign);
    ODConfig *c = makeConfig(bundle, @[@"--state-root", root.path, @"--port", [@(port) stringValue]], &error);
    CHECK(c != nil && c.port == port, error ?: @"Invalid scratch config");
    ODLauncher *l = launcher(c.root, c.port, c.command, 10, 8);
    CHECK(l.browserURL == nil, @"Not browsable while stopped");
    [l start];
    CHECK(l.phase == ODFailed && l.pid == 0 && l.browserURL == nil && [l.detail containsString:@"in use"], @"Must refuse an unrelated listener");
    int peer = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in address = { .sin_len = sizeof(address), .sin_family = AF_INET,
        .sin_port = htons(port), .sin_addr.s_addr = htonl(INADDR_LOOPBACK) };
    CHECK(peer >= 0 && connect(peer, (struct sockaddr *)&address, sizeof(address)) == 0, @"Unrelated listener was untouched");
    int accepted = accept(foreign, NULL, NULL);
    CHECK(accepted >= 0, @"Unrelated listener still accepts connections");
    close(peer);
    close(accepted);
    CHECK(![NSFileManager.defaultManager fileExistsAtPath:c.root.path], @"Busy port must not initialize state");
    close(foreign);
    for (int round = 0; round < 2; round++) {
        [l start];
        CHECK(l.phase == ODStarting && l.browserURL == nil, @"Not browsable before ownership and HTTP readiness");
        phase(l, ODReady, 11);
        CHECK([processExecutablePath(l.pid) hasSuffix:@"/Contents/Helpers/okdisk-native"], @"Running daemon must be bundled okdisk-native");
        CHECK(l.browserURL.port.unsignedIntegerValue == c.port && [l.browserURL.host isEqualToString:@"127.0.0.1"], @"Browser URL is the owned loopback UI");
        assertMode(c.root, 0700);
        assertMode(l.logURL, 0600);
        if (!round) {
            ODLauncher *duplicate = launcher(c.root, scratchPort(), c.command, 2, 1);
            [duplicate start];
            CHECK(duplicate.phase == ODFailed && duplicate.pid == 0 && [duplicate.detail containsString:@"locked"], @"A second launcher cannot reuse an active root");
        }
        pid_t child = l.pid;
        [l stop];
        CHECK(l.phase == ODStopping && l.browserURL == nil, @"Browser disabled as soon as stop is requested");
        [l start];
        CHECK(l.pid == child && l.phase == ODStopping, @"No overlapping restart during stop");
        phase(l, ODStopped, 9);
        CHECK(l.pid == 0 && l.browserURL == nil, @"Stop reaps the child");
    }
    [l start];
    CHECK(l.phase == ODStarting, @"Started a new child for startup cancellation");
    [l stop];
    phase(l, ODStopped, 9);
    CHECK(l.pid == 0 && l.browserURL == nil, @"Stop also works before readiness");
    printf("%s relocated bundle: busy port, readiness, stop/restart and private state passed\n", role.UTF8String);
}

static void testFixture(NSURL *scratch, NSString *fixture, NSString *mode) {
    uint16_t port = scratchPort();
    NSURL *root = [scratch URLByAppendingPathComponent:mode];
    NSArray *command = @[fixture, mode, [@(port) stringValue]];
    ODLauncher *l = launcher(root, port, command, [mode isEqualToString:@"stall"] ? 1.8 : 5, 0.75);
    [l start];
    if ([mode isEqualToString:@"crash"]) {
        phase(l, ODFailed, 3);
        CHECK([l.detail containsString:@"23"] && l.pid == 0 && l.browserURL == nil, @"Report startup crash without adopting a UI");
    } else if ([mode isEqualToString:@"slow"]) {
        NSURL *marker = [root URLByAppendingPathComponent:@"listening"];
        BOOL listened = waitFor(1.5, ^BOOL{ return [NSFileManager.defaultManager fileExistsAtPath:marker.path]; });
        CHECK(listened && l.phase == ODStarting && l.browserURL == nil, @"Listening alone isn't HTTP readiness");
        phase(l, ODReady, 5);
        CHECK(kill(l.pid, SIGKILL) == 0, @"Only kill the test child");
        phase(l, ODFailed, 2);
        CHECK(!l.browserURL && !l.pid, @"Unexpected exit revokes browser and clears ownership");
    } else if ([mode isEqualToString:@"stall"]) {
        phase(l, ODFailed, 4);
        CHECK([l.detail containsString:@"not ready"] && l.pid == 0 && l.browserURL == nil, @"Startup times out without a usable HTTP listener");
    } else {
        phase(l, ODReady, 5);
        [l stop];
        phase(l, ODFailed, 3);
        CHECK([l.detail containsString:@"did not stop"] && l.pid == 0 && l.browserURL == nil, @"Reap only this child when SIGTERM is ignored");
    }
    printf("%s fixture passed\n", mode.UTF8String);
}

int main(int argc, const char **argv) {
    @autoreleasepool {
        if (argc != 3) return 2;
        umask(0077);
        launchers = [NSMutableArray array];
        NSURL *scratch = [NSURL fileURLWithFileSystemRepresentation:argv[1] isDirectory:YES relativeToURL:nil];
        NSString *fixture = [NSString stringWithUTF8String:argv[2]];
        @try {
            testBundle(scratch, @"Server", ODServerConfig, 8770);
            for (NSString *mode in @[@"slow", @"stall", @"ignore", @"crash"]) testFixture(scratch, fixture, mode);
        } @catch (NSException *failure) {
            fprintf(stderr, "%s\n", failure.reason.UTF8String);
            for (ODLauncher *l in launchers) [l stop];
            waitFor(42, ^BOOL{
                for (ODLauncher *l in launchers) if (l.pid) return NO;
                return YES;
            });
            return 1;
        }
    }
    return 0;
}
