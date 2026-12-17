#import "MenuStatus.h"
#import "MenuController.h"
#import "AppConfig.h"
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define CHECK(predicate, message) do { if (!(predicate)) { fprintf(stderr, "%s:%d: %s\n", __FILE__, __LINE__, message); exit(1); } } while (0)

static NSURL *makeFakeBundle(NSURL *parent, NSString *name, BOOL hasCLI, BOOL hasGo, BOOL hasC) {
    NSURL *app = [parent URLByAppendingPathComponent:name isDirectory:YES];
    NSURL *helpers = [[app URLByAppendingPathComponent:@"Contents" isDirectory:YES]
                      URLByAppendingPathComponent:@"Helpers" isDirectory:YES];
    NSFileManager *fm = NSFileManager.defaultManager;
    CHECK([fm createDirectoryAtURL:helpers withIntermediateDirectories:YES attributes:nil error:NULL],
          "create fake bundle Helpers dir");
    NSData *stub = [@"#!/bin/sh\nexit 0\n" dataUsingEncoding:NSUTF8StringEncoding];
    NSDictionary *execAttrs = @{ NSFilePosixPermissions: @(0755) };
    if (hasCLI) {
        NSURL *p = [helpers URLByAppendingPathComponent:@"okdiskctl"];
        CHECK([stub writeToURL:p atomically:YES] && [fm setAttributes:execAttrs ofItemAtPath:p.path error:NULL], "write cli stub");
    }
    if (hasGo) {
        NSURL *p = [helpers URLByAppendingPathComponent:@"okdiskd"];
        CHECK([stub writeToURL:p atomically:YES] && [fm setAttributes:execAttrs ofItemAtPath:p.path error:NULL], "write go stub");
    }
    if (hasC) {
        NSURL *p = [helpers URLByAppendingPathComponent:@"okdisk-native"];
        CHECK([stub writeToURL:p atomically:YES] && [fm setAttributes:execAttrs ofItemAtPath:p.path error:NULL], "write c stub");
    }
    return app;
}

static void assertMode(NSURL *url, mode_t mode) {
    struct stat st;
    CHECK(lstat(url.fileSystemRepresentation, &st) == 0 && (st.st_mode & 0777) == mode, "unexpected file permissions");
}

static void testStatusButton(void) {
    NSButton *server = [[NSButton alloc] initWithFrame:NSZeroRect];
    NSString *name = @"OKDisk Server";
    ODConfigureStatusButton(server, name, ODStatusGlyphStorage);
    CHECK(server.title.length == 0 && server.imagePosition == NSImageOnly, "Status button must be icon-only");
    CHECK(server.image != nil && server.image.isTemplate, "Status icon must be a template image");
    CHECK([server.accessibilityLabel isEqualToString:name], "Status button must expose its app name to accessibility");
    CHECK([server.toolTip isEqualToString:[name stringByAppendingString:@": Stopped"]], "Initial tooltip must name the app and state");
    ODSetStatusButtonDetail(server, name, @"Running");
    CHECK([server.toolTip isEqualToString:[name stringByAppendingString:@": Running"]], "Tooltip must refresh without losing the app name");
    CHECK([server.accessibilityLabel isEqualToString:name], "A status change must preserve the accessibility label");
    NSData *serverIcon = server.image.TIFFRepresentation;
    CHECK(serverIcon.length > 0, "Status icon must render");
    NSImage *serverFallback = ODStatusImage(ODStatusGlyphStorage, NO);
    NSData *serverBitmap = serverFallback.TIFFRepresentation;
    CHECK(serverFallback.isTemplate && serverBitmap.length > 0, "Fallback glyph must also render as a template image");
}

static void testMenuAndPersistence(NSURL *scratch) {
    NSFileManager *fm = NSFileManager.defaultManager;
    NSURL *dualApp = makeFakeBundle(scratch, @"Dual.app", YES, YES, YES);
    NSURL *goOnlyApp = makeFakeBundle(scratch, @"GoOnly.app", YES, YES, NO);
    NSURL *cOnlyApp = makeFakeBundle(scratch, @"COnly.app", YES, NO, YES);
    NSURL *incompleteApp = makeFakeBundle(scratch, @"Incomplete.app", YES, NO, NO);

    // 1. Dual-backend menu defaults to Go without creating state root.
    NSURL *root1 = [scratch URLByAppendingPathComponent:@"state-dual" isDirectory:YES];
    NSString *error = nil;
    ODConfig *dualCfg = ODServerConfig([NSBundle bundleWithURL:dualApp], @[@"--state-root", root1.path, @"--port", @"18771"], &error);
    CHECK(dualCfg != nil && error == nil, "dual config must load");
    CHECK(dualCfg.defaultBackend == ODBackendGo, "dual bundle must default to Go");
    CHECK([dualCfg supportsBackend:ODBackendGo] && [dualCfg supportsBackend:ODBackendC], "dual bundle supports both backends");
    CHECK(![fm fileExistsAtPath:root1.path], "reading config must not create state root");

    ODMenuController *ctrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                          openTitle:@"Open Admin UI"
                                                             config:dualCfg
                                                        configError:nil
                                                         startGrace:5
                                                          stopGrace:5];
    __block int confirmCount = 0;
    __block int errorCount = 0;
    __block NSString *lastPresentedError = nil;
    ctrl.confirmRestart = ^BOOL(ODBackend from, ODBackend to) {
        (void)from; (void)to;
        confirmCount++;
        return YES;
    };
    ctrl.presentError = ^(NSString *title, NSString *message) {
        (void)title;
        errorCount++;
        lastPresentedError = message;
    };

    CHECK(![fm fileExistsAtPath:root1.path], "loading missing preference must not create state root");
    CHECK(!ctrl.menu.autoenablesItems && ctrl.backendMenuItem.submenu != nil && !ctrl.backendMenuItem.submenu.autoenablesItems,
          "menu and Backend submenu must disable autoenablesItems");
    CHECK([ctrl.backendMenuItem.title isEqualToString:@"Backend"], "Backend submenu title");
    CHECK([ctrl.goBackendItem.title isEqualToString:@"Go (okdiskd)"], "Go submenu item title");
    CHECK([ctrl.cBackendItem.title isEqualToString:@"C (okdisk-native)"], "C submenu item title");
    CHECK(ctrl.activeBackend == ODBackendGo, "default active backend is Go");
    CHECK(ctrl.goBackendItem.state == NSControlStateValueOn && ctrl.cBackendItem.state == NSControlStateValueOff,
          "Go checked, C unchecked by default");
    CHECK(ctrl.backendMenuItem.enabled && ctrl.goBackendItem.enabled && ctrl.cBackendItem.enabled,
          "Backend items enabled in dual bundle");
    CHECK(ctrl.startItem.enabled && !ctrl.stopItem.enabled && !ctrl.openItem.enabled,
          "Start enabled, Stop and Open disabled while stopped");

    // 2. Switching while stopped: no confirmation, stays stopped, persists C (mode 0600 inside 0700).
    [ctrl selectCBackend:nil];
    CHECK(confirmCount == 0 && errorCount == 0, "stopped switch must not prompt or error");
    CHECK(ctrl.activeBackend == ODBackendC, "active backend updated to C");
    CHECK(ctrl.launcher.pid == 0 && ctrl.launcher.phase == ODStopped, "stopped switch must keep daemon stopped");
    CHECK(ctrl.goBackendItem.state == NSControlStateValueOff && ctrl.cBackendItem.state == NSControlStateValueOn,
          "checkmark moved to C");
    CHECK([ctrl.launcher.command.firstObject.lastPathComponent isEqualToString:@"okdisk-native"],
          "launcher command updated to okdisk-native");
    NSURL *prefFile = [root1 URLByAppendingPathComponent:@"backend"];
    assertMode(root1, 0700);
    assertMode(prefFile, 0600);
    NSString *saved = [NSString stringWithContentsOfURL:prefFile encoding:NSUTF8StringEncoding error:NULL];
    CHECK([saved isEqualToString:@"c\n"], "persisted backend file must contain 'c\\n'");

    // Selecting already-active backend is a no-op.
    [ctrl selectCBackend:nil];
    CHECK(confirmCount == 0 && errorCount == 0, "selecting active backend is a no-op");

    // 3. Reloading a fresh controller from the same state root restores C.
    ODMenuController *reloaded = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                              openTitle:@"Open Admin UI"
                                                                 config:dualCfg
                                                            configError:nil
                                                             startGrace:5
                                                              stopGrace:5];
    CHECK(reloaded.activeBackend == ODBackendC, "reloaded controller must restore persisted C");
    CHECK(reloaded.cBackendItem.state == NSControlStateValueOn && reloaded.goBackendItem.state == NSControlStateValueOff,
          "reloaded controller checkmarks C");
    CHECK([reloaded.launcher.command.firstObject.lastPathComponent isEqualToString:@"okdisk-native"],
          "reloaded launcher uses okdisk-native");

    // 4. Single-backend Go-only bundle on state root persisted as C falls back cleanly without overwriting file.
    ODConfig *goOnlyCfg = ODServerConfig([NSBundle bundleWithURL:goOnlyApp], @[@"--state-root", root1.path, @"--port", @"18772"], &error);
    CHECK(goOnlyCfg != nil && [goOnlyCfg supportsBackend:ODBackendGo] && ![goOnlyCfg supportsBackend:ODBackendC],
          "Go-only config supports only Go");
    ODMenuController *goOnlyCtrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                                openTitle:@"Open Admin UI"
                                                                   config:goOnlyCfg
                                                              configError:nil
                                                               startGrace:5
                                                                stopGrace:5];
    CHECK(goOnlyCtrl.activeBackend == ODBackendGo, "Go-only bundle falls back to Go");
    CHECK(goOnlyCtrl.goBackendItem.enabled && goOnlyCtrl.goBackendItem.state == NSControlStateValueOn, "Go item enabled and checked");
    CHECK(!goOnlyCtrl.cBackendItem.enabled && goOnlyCtrl.cBackendItem.state == NSControlStateValueOff, "C item disabled and unchecked");
    [goOnlyCtrl selectCBackend:nil];
    CHECK(goOnlyCtrl.activeBackend == ODBackendGo, "selecting unavailable C is ignored");
    saved = [NSString stringWithContentsOfURL:prefFile encoding:NSUTF8StringEncoding error:NULL];
    CHECK([saved isEqualToString:@"c\n"], "Go-only fallback must not overwrite saved preference");

    // 5. Single-backend C-only bundle defaults to C and disables Go.
    NSURL *rootCOnly = [scratch URLByAppendingPathComponent:@"state-conly" isDirectory:YES];
    ODConfig *cOnlyCfg = ODServerConfig([NSBundle bundleWithURL:cOnlyApp], @[@"--state-root", rootCOnly.path, @"--port", @"18773"], &error);
    CHECK(cOnlyCfg != nil && cOnlyCfg.defaultBackend == ODBackendC && [cOnlyCfg supportsBackend:ODBackendC] && ![cOnlyCfg supportsBackend:ODBackendGo],
          "C-only config supports only C");
    ODMenuController *cOnlyCtrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                               openTitle:@"Open Admin UI"
                                                                  config:cOnlyCfg
                                                             configError:nil
                                                              startGrace:5
                                                               stopGrace:5];
    CHECK(cOnlyCtrl.activeBackend == ODBackendC && cOnlyCtrl.cBackendItem.enabled && cOnlyCtrl.cBackendItem.state == NSControlStateValueOn &&
          !cOnlyCtrl.goBackendItem.enabled && cOnlyCtrl.goBackendItem.state == NSControlStateValueOff,
          "C-only bundle enables/checks C and disables Go");

    // 6. Incomplete bundle fails cleanly and disables controls.
    error = nil;
    ODConfig *badCfg = ODServerConfig([NSBundle bundleWithURL:incompleteApp], @[@"--state-root", root1.path], &error);
    CHECK(badCfg == nil && [error hasPrefix:@"Incomplete "], "incomplete bundle fails cleanly");
    ODMenuController *badCtrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                             openTitle:@"Open Admin UI"
                                                                config:nil
                                                           configError:error
                                                            startGrace:5
                                                             stopGrace:5];
    CHECK(!badCtrl.startItem.enabled && !badCtrl.stopItem.enabled && !badCtrl.openItem.enabled &&
          !badCtrl.backendMenuItem.enabled && [badCtrl.statusItem.title hasPrefix:@"Incomplete "],
          "incomplete bundle disables all actions and displays error");

    // 7. Symlinked backend preference file is refused on load AND save (never followed).
    NSURL *symRoot = [scratch URLByAppendingPathComponent:@"state-symlink" isDirectory:YES];
    NSURL *outside = [scratch URLByAppendingPathComponent:@"outside-target"];
    CHECK([@"untouched\n" writeToURL:outside atomically:YES encoding:NSUTF8StringEncoding error:NULL], "write outside target");
    CHECK(mkdir(symRoot.fileSystemRepresentation, 0700) == 0, "mkdir symRoot");
    NSURL *symPref = [symRoot URLByAppendingPathComponent:@"backend"];
    CHECK(symlink(outside.fileSystemRepresentation, symPref.fileSystemRepresentation) == 0, "create backend symlink");
    ODConfig *symCfg = ODServerConfig([NSBundle bundleWithURL:dualApp], @[@"--state-root", symRoot.path, @"--port", @"18774"], &error);
    ODMenuController *symCtrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                             openTitle:@"Open Admin UI"
                                                                config:symCfg
                                                           configError:nil
                                                            startGrace:5
                                                             stopGrace:5];
    __block int symErrors = 0;
    symCtrl.presentError = ^(NSString *title, NSString *message) { (void)title; (void)message; symErrors++; };
    CHECK(!symCtrl.startItem.enabled && [symCtrl.statusItem.title containsString:@"regular file"],
          "symlinked backend preference must block startup with visible error");
    [symCtrl startIfReady];
    CHECK(symCtrl.launcher.pid == 0 && symErrors == 1, "startIfReady must not launch on symlinked preference");
    [symCtrl selectCBackend:nil];
    CHECK(symErrors == 2, "save over symlinked preference must fail visibly");
    NSString *outsideText = [NSString stringWithContentsOfURL:outside encoding:NSUTF8StringEncoding error:NULL];
    CHECK([outsideText isEqualToString:@"untouched\n"], "symlink target must never be modified");

    // 8. Insecure permissions (0644 on backend, 0755 on root) are refused.
    NSURL *permRoot = [scratch URLByAppendingPathComponent:@"state-perm" isDirectory:YES];
    CHECK(mkdir(permRoot.fileSystemRepresentation, 0700) == 0, "mkdir permRoot");
    NSURL *permPref = [permRoot URLByAppendingPathComponent:@"backend"];
    int pfd = open(permPref.fileSystemRepresentation, O_WRONLY | O_CREAT | O_EXCL, 0644);
    CHECK(pfd >= 0 && write(pfd, "c\n", 2) == 2 && close(pfd) == 0, "create 0644 backend file");
    CHECK(chmod(permPref.fileSystemRepresentation, 0644) == 0, "set 0644");
    ODBackend loaded = ODBackendGo;
    BOOL found = NO;
    NSString *permErr = nil;
    CHECK(!ODLoadPersistedBackend(permRoot, &loaded, &found, &permErr) && [permErr containsString:@"0600"],
          "0644 backend file must be refused");
    CHECK(chmod(permRoot.fileSystemRepresentation, 0755) == 0, "set 0755 on root");
    CHECK(!ODSavePersistedBackend(permRoot, ODBackendC, &permErr) && [permErr containsString:@"0700"],
          "0755 state root must be refused");

    // 9. Corrupt content in a valid 0600 file blocks auto-start, then recovers cleanly via menu selection.
    NSURL *corruptRoot = [scratch URLByAppendingPathComponent:@"state-corrupt" isDirectory:YES];
    CHECK(mkdir(corruptRoot.fileSystemRepresentation, 0700) == 0, "mkdir corruptRoot");
    NSURL *corruptPref = [corruptRoot URLByAppendingPathComponent:@"backend"];
    int cfd = open(corruptPref.fileSystemRepresentation, O_WRONLY | O_CREAT | O_EXCL, 0600);
    CHECK(cfd >= 0 && write(cfd, "rust\n", 5) == 5 && close(cfd) == 0, "write corrupt backend");
    ODConfig *corruptCfg = ODServerConfig([NSBundle bundleWithURL:dualApp], @[@"--state-root", corruptRoot.path, @"--port", @"18775"], &error);
    ODMenuController *corruptCtrl = [[ODMenuController alloc] initWithName:@"OKDisk Server"
                                                                 openTitle:@"Open Admin UI"
                                                                    config:corruptCfg
                                                               configError:nil
                                                                startGrace:5
                                                                 stopGrace:5];
    CHECK(!corruptCtrl.startItem.enabled && corruptCtrl.goBackendItem.state == NSControlStateValueOff &&
          corruptCtrl.cBackendItem.state == NSControlStateValueOff &&
          [corruptCtrl.statusItem.title containsString:@"Invalid backend"],
          "corrupt backend preference disables start and clears checkmarks");
    [corruptCtrl selectGoBackend:nil];
    CHECK(corruptCtrl.startItem.enabled && corruptCtrl.activeBackend == ODBackendGo &&
          corruptCtrl.goBackendItem.state == NSControlStateValueOn,
          "selecting Go recovers cleanly from corrupt content");
    saved = [NSString stringWithContentsOfURL:corruptPref encoding:NSUTF8StringEncoding error:NULL];
    CHECK([saved isEqualToString:@"go\n"], "recovered preference persisted as go");

    // 10. Read-only (0500) state root refuses save visibly.
    NSURL *roRoot = [scratch URLByAppendingPathComponent:@"state-ro" isDirectory:YES];
    CHECK(mkdir(roRoot.fileSystemRepresentation, 0700) == 0 && chmod(roRoot.fileSystemRepresentation, 0500) == 0, "mkdir roRoot");
    NSString *roErr = nil;
    CHECK(!ODSavePersistedBackend(roRoot, ODBackendC, &roErr) && roErr.length > 0, "read-only root refuses save");
    chmod(roRoot.fileSystemRepresentation, 0700);
}

int main(void) {
    @autoreleasepool {
        umask(0077);
        // Exercise real AppKit button and menu without creating a status item or running the app.
        [NSApplication sharedApplication];
        testStatusButton();

        char tmpl[PATH_MAX];
        const char *tmp = getenv("TMPDIR") ?: "/tmp";
        snprintf(tmpl, sizeof(tmpl), "%s/okdisk-menu-test.XXXXXX", tmp);
        CHECK(mkdtemp(tmpl) != NULL, "create scratch dir");
        NSURL *scratch = [NSURL fileURLWithFileSystemRepresentation:tmpl isDirectory:YES relativeToURL:nil];
        @try {
            testMenuAndPersistence(scratch);
        } @finally {
            [NSFileManager.defaultManager removeItemAtURL:scratch error:NULL];
        }
        puts("PASS: Server status button, Backend submenu, checkmarks, persistence, and error handling");
    }
    return 0;
}
