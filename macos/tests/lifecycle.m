#import "Launcher.h"
#import "AppConfig.h"
#import "AppConfigInternal.h"
#import "MenuController.h"
#include <arpa/inet.h>
#include <errno.h>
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

static BOOL pidIsGone(pid_t pid) {
    return kill(pid, 0) != 0 && errno == ESRCH;
}

static void testBundle(NSURL *scratch, NSString *role, ODConfigFactory makeConfig, uint16_t defaultPort, NSString *backendMode) {
    NSURL *app = [scratch URLByAppendingPathComponent:[NSString stringWithFormat:@"Relocated Apps/OKDisk %@.app", role]];
    NSURL *root = [scratch URLByAppendingPathComponent:[role stringByAppendingString:@" State"]];
    NSBundle *bundle = [NSBundle bundleWithURL:app];
    NSString *error = nil;
    ODConfig *defaults = makeConfig(bundle, @[], &error);
    CHECK(defaults != nil && defaults.port == defaultPort, error ?: @"Default port");
    CHECK([defaults.root.lastPathComponent isEqualToString:[@"OKDisk " stringByAppendingString:role]], @"Private default root");
    if ([backendMode isEqualToString:@"both"]) {
        CHECK([defaults supportsBackend:ODBackendGo] && [defaults supportsBackend:ODBackendC] && defaults.defaultBackend == ODBackendGo,
              @"Dual-backend bundle must expose Go and C with Go default");
    } else if ([backendMode isEqualToString:@"go"]) {
        CHECK([defaults supportsBackend:ODBackendGo] && ![defaults supportsBackend:ODBackendC] && defaults.defaultBackend == ODBackendGo,
              @"Go-only bundle must expose only Go");
    } else if ([backendMode isEqualToString:@"c"]) {
        CHECK(![defaults supportsBackend:ODBackendGo] && [defaults supportsBackend:ODBackendC] && defaults.defaultBackend == ODBackendC,
              @"C-only bundle must expose only C");
    }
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

static void testDualBackendSwitching(NSURL *scratch) {
    NSURL *app = [scratch URLByAppendingPathComponent:@"Relocated Apps/OKDisk Server.app"];
    NSURL *root = [scratch URLByAppendingPathComponent:@"Dual Switch State"];
    NSBundle *bundle = [NSBundle bundleWithURL:app];
    uint16_t port = scratchPort();
    NSString *error = nil;
    ODConfig *cfg = ODServerConfig(bundle, @[@"--state-root", root.path, @"--port", [@(port) stringValue]], &error);
    CHECK(cfg != nil && [cfg supportsBackend:ODBackendGo] && [cfg supportsBackend:ODBackendC],
          error ?: @"Dual config required for Go->C->Go test");

    // 1. Fresh app launch starts Go by default.
    ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                          openTitle:@"Open Admin UI"
                                                             config:cfg
                                                        configError:nil
                                                         startGrace:12
                                                          stopGrace:10];
    [launchers addObject:ctrl.launcher];

    __block int confirmCount = 0;
    __block BOOL confirmAnswer = NO;
    __block ODBackend lastFrom = ODBackendGo, lastTo = ODBackendGo;
    __block NSMutableArray<NSString *> *errors = [NSMutableArray array];
    ctrl.confirmRestart = ^BOOL(ODBackend from, ODBackend to) {
        confirmCount++;
        lastFrom = from;
        lastTo = to;
        return confirmAnswer;
    };
    ctrl.presentError = ^(NSString *title, NSString *message) {
        [errors addObject:[NSString stringWithFormat:@"%@: %@", title, message]];
    };

    CHECK(ctrl.activeBackend == ODBackendGo && ctrl.goBackendItem.state == NSControlStateValueOn &&
          ctrl.cBackendItem.state == NSControlStateValueOff, @"Initial default is Go");
    [ctrl startIfReady];
    phase(ctrl.launcher, ODReady, 12);
    pid_t goPid1 = ctrl.launcher.pid;
    NSString *goExec = processExecutablePath(goPid1);
    CHECK([goExec hasSuffix:@"/Contents/Helpers/okdiskd"], @"Initial running process must be bundled okdiskd");
    CHECK(ctrl.openItem.enabled && ctrl.stopItem.enabled && !ctrl.startItem.enabled && ctrl.backendMenuItem.enabled,
          @"Menu state while Go is running");
    NSURL *prefFile = [root URLByAppendingPathComponent:@"backend"];
    CHECK(![NSFileManager.defaultManager fileExistsAtPath:prefFile.path], @"Default launch does not write backend file");

    // 2. Switching Go -> C while running and clicking Cancel leaves Go running untouched.
    confirmAnswer = NO;
    [ctrl selectCBackend:nil];
    CHECK(confirmCount == 1 && lastFrom == ODBackendGo && lastTo == ODBackendC, @"Confirm prompt must fire for Go->C");
    CHECK(ctrl.launcher.pid == goPid1 && ctrl.launcher.phase == ODReady && !ctrl.switching, @"Cancel keeps Go running");
    CHECK(ctrl.activeBackend == ODBackendGo && ctrl.goBackendItem.state == NSControlStateValueOn, @"Cancel keeps Go checked");
    CHECK(![NSFileManager.defaultManager fileExistsAtPath:prefFile.path], @"Cancel must not persist C");

    // 3. Switching Go -> C while running and confirming stops Go, persists C, starts C, prevents races.
    confirmAnswer = YES;
    [ctrl selectCBackend:nil];
    CHECK(confirmCount == 2 && ctrl.switching, @"Confirm enters switching state");
    CHECK(!ctrl.startItem.enabled && !ctrl.stopItem.enabled && !ctrl.openItem.enabled && !ctrl.backendMenuItem.enabled,
          @"Actions and Backend menu disabled while switching");
    // Attempt racing actions during switch: all must be ignored.
    [ctrl selectGoBackend:nil];
    [ctrl startAction:nil];
    [ctrl stopAction:nil];
    CHECK(ctrl.switching, @"Racing actions during switch must be ignored");

    CHECK(waitFor(15, ^BOOL{ return !ctrl.switching && ctrl.launcher.phase == ODReady; }),
          @"Go->C switch must reach ODReady on C");
    CHECK(errors.count == 0, @"Go->C switch must not report errors");
    CHECK(pidIsGone(goPid1), @"Previous Go daemon must be stopped and gone");
    pid_t cPid1 = ctrl.launcher.pid;
    CHECK(cPid1 != 0 && cPid1 != goPid1, @"C daemon must be a new child");
    NSString *cExec = processExecutablePath(cPid1);
    CHECK([cExec hasSuffix:@"/Contents/Helpers/okdisk-native"], @"Switched process must be bundled okdisk-native");
    CHECK(ctrl.activeBackend == ODBackendC && ctrl.cBackendItem.state == NSControlStateValueOn &&
          ctrl.goBackendItem.state == NSControlStateValueOff, @"Checkmark updated to C");
    assertMode(prefFile, 0600);
    CHECK([[NSString stringWithContentsOfURL:prefFile encoding:NSUTF8StringEncoding error:NULL] isEqualToString:@"c\n"],
          @"Persisted preference must be c");
    CHECK(ctrl.launcher.browserURL.port.unsignedIntegerValue == port, @"C daemon owns the same loopback port");

    // 4. Clean quit + relaunch restores persisted C and launches okdisk-native.
    __block BOOL terminated = NO;
    ctrl.readyToTerminate = ^{ terminated = YES; };
    CHECK(![ctrl beginTermination], @"beginTermination must wait for owned C daemon");
    CHECK(waitFor(10, ^BOOL{ return terminated && ctrl.launcher.pid == 0; }), @"App termination stops owned C daemon");
    CHECK(pidIsGone(cPid1), @"C daemon exited cleanly on quit");

    ODMenuController *ctrl2 = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                           openTitle:@"Open Admin UI"
                                                              config:cfg
                                                         configError:nil
                                                          startGrace:12
                                                           stopGrace:10];
    [launchers addObject:ctrl2.launcher];
    ctrl2.confirmRestart = ^BOOL(ODBackend from, ODBackend to) {
        (void)from; (void)to;
        confirmCount++;
        return YES;
    };
    ctrl2.presentError = ^(NSString *title, NSString *message) {
        [errors addObject:[NSString stringWithFormat:@"%@: %@", title, message]];
    };
    CHECK(ctrl2.activeBackend == ODBackendC && ctrl2.cBackendItem.state == NSControlStateValueOn,
          @"Relaunched controller restores persisted C");
    [ctrl2 startIfReady];
    phase(ctrl2.launcher, ODReady, 12);
    pid_t cPid2 = ctrl2.launcher.pid;
    CHECK([processExecutablePath(cPid2) hasSuffix:@"/Contents/Helpers/okdisk-native"],
          @"Relaunched controller launches okdisk-native");

    // 5. Switch C -> Go while running.
    [ctrl2 selectGoBackend:nil];
    CHECK(waitFor(15, ^BOOL{ return !ctrl2.switching && ctrl2.launcher.phase == ODReady; }),
          @"C->Go switch must reach ODReady on Go");
    CHECK(pidIsGone(cPid2), @"Previous C daemon stopped cleanly");
    pid_t goPid2 = ctrl2.launcher.pid;
    CHECK([processExecutablePath(goPid2) hasSuffix:@"/Contents/Helpers/okdiskd"],
          @"C->Go switched back to bundled okdiskd");
    CHECK(ctrl2.activeBackend == ODBackendGo && ctrl2.goBackendItem.state == NSControlStateValueOn,
          @"Checkmark updated back to Go");
    CHECK([[NSString stringWithContentsOfURL:prefFile encoding:NSUTF8StringEncoding error:NULL] isEqualToString:@"go\n"],
          @"Persisted preference updated back to go");

    // 6. Stop Go, switch Go -> C while stopped (must NOT prompt and must NOT auto-start), then Start C.
    [ctrl2 stopAction:nil];
    phase(ctrl2.launcher, ODStopped, 10);
    CHECK(pidIsGone(goPid2), @"Go daemon stopped cleanly");
    int beforeStoppedSwitch = confirmCount;
    [ctrl2 selectCBackend:nil];
    CHECK(confirmCount == beforeStoppedSwitch, @"Switching while stopped must not prompt");
    CHECK(ctrl2.launcher.pid == 0 && ctrl2.launcher.phase == ODStopped && ctrl2.activeBackend == ODBackendC,
          @"Switching while stopped keeps daemon stopped and selects C");
    [ctrl2 startAction:nil];
    phase(ctrl2.launcher, ODReady, 12);
    pid_t cPid3 = ctrl2.launcher.pid;
    CHECK([processExecutablePath(cPid3) hasSuffix:@"/Contents/Helpers/okdisk-native"],
          @"Manual Start after stopped switch launches C");
    [ctrl2 stopAction:nil];
    phase(ctrl2.launcher, ODStopped, 10);
    CHECK(pidIsGone(cPid3), @"Final C stop clean");

    // Verify service.log recorded both okdiskd and okdisk-native on the exact same state root.
    NSString *log = [NSString stringWithContentsOfURL:ctrl2.launcher.logURL encoding:NSUTF8StringEncoding error:NULL];
    CHECK([log containsString:@"okdiskd: admin site"] && [log containsString:@"okdisk-native: admin site"],
          @"service.log must record real Go and C daemon runs on the shared scratch state");
    CHECK(errors.count == 0, @"Dual backend Go->C->Go flow must complete without errors");
    printf("Dual-backend Go->C->Go switching, persistence, and relaunch passed\n");
}

static ODConfig *makeFixtureConfig(NSURL *root, uint16_t port, NSArray<NSString *> *goCmd, NSArray<NSString *> *cCmd) {
    NSString *err = nil;
    ODConfig *cfg = [ODConfig parseArguments:@[@"--state-root", root.path, @"--port", [@(port) stringValue]]
                                 defaultPort:port
                             applicationName:@"OKDisk Server"
                                      python:NULL
                                       error:&err];
    CHECK(cfg != nil, err ?: @"parse fixture config");
    [cfg setCommand:goCmd forBackend:ODBackendGo];
    [cfg setCommand:cCmd forBackend:ODBackendC];
    cfg.availableBackends = ODBackendMaskGo | ODBackendMaskC;
    cfg.defaultBackend = ODBackendGo;
    cfg.command = goCmd;
    return cfg;
}

static void testSwitchFailureCases(NSURL *scratch, NSString *fixture) {
    // A. Old daemon ignores SIGTERM during switch -> switch aborted visibly, old backend kept, new daemon never started.
    {
        uint16_t port = scratchPort();
        NSURL *root = [scratch URLByAppendingPathComponent:@"switch-ignore" isDirectory:YES];
        NSArray *goCmd = @[fixture, @"ignore", [@(port) stringValue]];
        NSArray *cCmd = @[fixture, @"slow", [@(port) stringValue]];
        ODConfig *cfg = makeFixtureConfig(root, port, goCmd, cCmd);
        ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                              openTitle:@"Open Admin UI"
                                                                 config:cfg
                                                            configError:nil
                                                             startGrace:5
                                                              stopGrace:0.75];
        [launchers addObject:ctrl.launcher];
        __block NSString *errMsg = nil;
        ctrl.confirmRestart = ^BOOL(ODBackend f, ODBackend t) { (void)f; (void)t; return YES; };
        ctrl.presentError = ^(NSString *title, NSString *message) { (void)title; errMsg = message; };

        [ctrl startIfReady];
        phase(ctrl.launcher, ODReady, 5);
        pid_t ignoredPid = ctrl.launcher.pid;
        [ctrl selectCBackend:nil];
        CHECK(ctrl.switching, @"Switch started for ignore fixture");
        CHECK(waitFor(4, ^BOOL{ return !ctrl.switching && ctrl.launcher.pid == 0 && ctrl.launcher.phase == ODFailed; }),
              @"Ignored daemon must fail stop and abort switch");
        CHECK(pidIsGone(ignoredPid), @"Ignored child was terminated and reaped");
        CHECK(ctrl.activeBackend == ODBackendGo && ctrl.goBackendItem.state == NSControlStateValueOn,
              @"Aborted switch must keep Go selected");
        CHECK(errMsg != nil && [errMsg containsString:@"did not stop"], @"Aborted switch must surface visible error");
        CHECK(![NSFileManager.defaultManager fileExistsAtPath:[root URLByAppendingPathComponent:@"backend"].path],
              @"Aborted switch must not persist C");
        printf("switch failure (ignored SIGTERM) passed\n");
    }

    // B. New backend crashes on startup during switch -> error surfaced visibly, recovery to Go while stopped works.
    {
        uint16_t port = scratchPort();
        NSURL *root = [scratch URLByAppendingPathComponent:@"switch-crash" isDirectory:YES];
        NSArray *goCmd = @[fixture, @"slow", [@(port) stringValue]];
        NSArray *cCmd = @[fixture, @"crash", [@(port) stringValue]];
        ODConfig *cfg = makeFixtureConfig(root, port, goCmd, cCmd);
        ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                              openTitle:@"Open Admin UI"
                                                                 config:cfg
                                                            configError:nil
                                                             startGrace:5
                                                              stopGrace:2];
        [launchers addObject:ctrl.launcher];
        __block NSString *errMsg = nil;
        __block int confirms = 0;
        ctrl.confirmRestart = ^BOOL(ODBackend f, ODBackend t) { (void)f; (void)t; confirms++; return YES; };
        ctrl.presentError = ^(NSString *title, NSString *message) { (void)title; errMsg = message; };

        [ctrl startIfReady];
        phase(ctrl.launcher, ODReady, 5);
        [ctrl selectCBackend:nil];
        CHECK(waitFor(6, ^BOOL{ return !ctrl.switching && ctrl.launcher.pid == 0 && ctrl.launcher.phase == ODFailed; }),
              @"Crashing target backend must fail cleanly");
        CHECK(errMsg != nil && [errMsg containsString:@"23"], @"Crashing target backend must report exit code visibly");
        CHECK(ctrl.activeBackend == ODBackendC, @"Persisted switch moved to C before C crashed");
        // Recover by switching back to Go while stopped (no prompt) and starting.
        int before = confirms;
        [ctrl selectGoBackend:nil];
        CHECK(confirms == before && ctrl.launcher.phase == ODStopped && ctrl.activeBackend == ODBackendGo,
              @"Can switch back to Go while stopped after failure");
        [ctrl startAction:nil];
        phase(ctrl.launcher, ODReady, 5);
        [ctrl stopAction:nil];
        phase(ctrl.launcher, ODStopped, 4);
        printf("switch failure (target crash + recovery) passed\n");
    }

    // C. New backend stalls during switch -> times out, stops stalled child, surfaces visible error.
    {
        uint16_t port = scratchPort();
        NSURL *root = [scratch URLByAppendingPathComponent:@"switch-stall" isDirectory:YES];
        NSArray *goCmd = @[fixture, @"slow", [@(port) stringValue]];
        NSArray *cCmd = @[fixture, @"stall", [@(port) stringValue]];
        ODConfig *cfg = makeFixtureConfig(root, port, goCmd, cCmd);
        ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                              openTitle:@"Open Admin UI"
                                                                 config:cfg
                                                            configError:nil
                                                             startGrace:1.8
                                                              stopGrace:1.0];
        [launchers addObject:ctrl.launcher];
        __block NSString *errMsg = nil;
        ctrl.confirmRestart = ^BOOL(ODBackend f, ODBackend t) { (void)f; (void)t; return YES; };
        ctrl.presentError = ^(NSString *title, NSString *message) { (void)title; errMsg = message; };

        [ctrl startIfReady];
        phase(ctrl.launcher, ODReady, 5);
        [ctrl selectCBackend:nil];
        CHECK(waitFor(6, ^BOOL{ return !ctrl.switching && ctrl.launcher.pid == 0 && ctrl.launcher.phase == ODFailed; }),
              @"Stalling target backend must time out and stop");
        CHECK(errMsg != nil && [errMsg containsString:@"not ready"], @"Stalling target must report readiness timeout visibly");
        printf("switch failure (target stall) passed\n");
    }

    // D. Symlinked backend file planted while running -> switch fails visibly BEFORE stopping running daemon.
    {
        uint16_t port = scratchPort();
        NSURL *root = [scratch URLByAppendingPathComponent:@"switch-symlink" isDirectory:YES];
        NSArray *goCmd = @[fixture, @"slow", [@(port) stringValue]];
        NSArray *cCmd = @[fixture, @"slow", [@(port) stringValue]];
        ODConfig *cfg = makeFixtureConfig(root, port, goCmd, cCmd);
        ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                              openTitle:@"Open Admin UI"
                                                                 config:cfg
                                                            configError:nil
                                                             startGrace:5
                                                              stopGrace:2];
        [launchers addObject:ctrl.launcher];
        __block NSString *errMsg = nil;
        ctrl.confirmRestart = ^BOOL(ODBackend f, ODBackend t) { (void)f; (void)t; return YES; };
        ctrl.presentError = ^(NSString *title, NSString *message) { (void)title; errMsg = message; };

        [ctrl startIfReady];
        phase(ctrl.launcher, ODReady, 5);
        pid_t runningPid = ctrl.launcher.pid;
        NSURL *symPref = [root URLByAppendingPathComponent:@"backend"];
        CHECK(symlink("/tmp/okdisk-should-not-touch", symPref.fileSystemRepresentation) == 0, @"plant symlink");
        [ctrl selectCBackend:nil];
        CHECK(!ctrl.switching && ctrl.launcher.pid == runningPid && ctrl.launcher.phase == ODReady,
              @"Unsafe preference file must fail before stopping healthy daemon");
        CHECK(errMsg != nil && [errMsg containsString:@"regular file"], @"Unsafe preference error reported visibly");
        [ctrl stopAction:nil];
        phase(ctrl.launcher, ODStopped, 4);
        printf("switch failure (unsafe preference pre-check) passed\n");
    }

    // E. Quit while switch is stopping old daemon cancels switch and never spawns target backend.
    {
        uint16_t port = scratchPort();
        NSURL *root = [scratch URLByAppendingPathComponent:@"switch-quit" isDirectory:YES];
        NSArray *goCmd = @[fixture, @"ignore", [@(port) stringValue]];
        NSArray *cCmd = @[fixture, @"slow", [@(port) stringValue]];
        ODConfig *cfg = makeFixtureConfig(root, port, goCmd, cCmd);
        ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                              openTitle:@"Open Admin UI"
                                                                 config:cfg
                                                            configError:nil
                                                             startGrace:5
                                                              stopGrace:0.5];
        [launchers addObject:ctrl.launcher];
        __block BOOL terminated = NO;
        ctrl.confirmRestart = ^BOOL(ODBackend f, ODBackend t) { (void)f; (void)t; return YES; };
        ctrl.readyToTerminate = ^{ terminated = YES; };

        [ctrl startIfReady];
        phase(ctrl.launcher, ODReady, 5);
        pid_t firstPid = ctrl.launcher.pid;
        [ctrl selectCBackend:nil];
        CHECK(ctrl.switching, @"Switch in progress");
        CHECK(![ctrl beginTermination], @"beginTermination waits for stopping child");
        CHECK(!ctrl.switching && ctrl.quitting, @"Quit cancels pending switch");
        CHECK(waitFor(3, ^BOOL{ return terminated && ctrl.launcher.pid == 0; }), @"Termination finishes after child exit");
        CHECK(pidIsGone(firstPid), @"Owned child exited");
        CHECK(![NSFileManager.defaultManager fileExistsAtPath:[root URLByAppendingPathComponent:@"backend"].path],
              @"Quit during switch must not persist target backend");
        printf("switch failure (quit during switch) passed\n");
    }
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
        if (argc != 3 && argc != 4) return 2;
        umask(0077);
        [NSApplication sharedApplication];
        launchers = [NSMutableArray array];
        NSURL *scratch = [NSURL fileURLWithFileSystemRepresentation:argv[1] isDirectory:YES relativeToURL:nil];
        NSString *fixture = [NSString stringWithUTF8String:argv[2]];
        NSString *backendMode = argc == 4 ? [NSString stringWithUTF8String:argv[3]] : @"both";
        @try {
            testBundle(scratch, @"Server", ODServerConfig, 8770, backendMode);
            if ([backendMode isEqualToString:@"both"]) {
                testDualBackendSwitching(scratch);
            }
            for (NSString *mode in @[@"slow", @"stall", @"ignore", @"crash"]) testFixture(scratch, fixture, mode);
            testSwitchFailureCases(scratch, fixture);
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
