#import "AppConfigInternal.h"

ODConfig *ODServerConfig(NSBundle *bundle, NSArray<NSString *> *arguments, NSString **error) {
    ODConfig *config = [ODConfig parseArguments:arguments defaultPort:8770 applicationName:@"OKDisk Server"
                                        python:NULL error:error];
    if (!config) return nil;
    NSURL *helpers = ODHelpersURL(bundle);
    NSString *port = [@(config.port) stringValue];
    NSString *state = [config.root URLByAppendingPathComponent:@"state" isDirectory:YES].path;
    NSString *serviceDir = [config.root URLByAppendingPathComponent:@"service" isDirectory:YES].path;
    NSFileManager *fm = NSFileManager.defaultManager;
    NSString *cli = [helpers URLByAppendingPathComponent:@"okdiskctl"].path;
    if (![fm isExecutableFileAtPath:cli]) {
        *error = @"Incomplete Server bundle (okdiskctl missing)";
        return nil;
    }
    NSString *goDaemon = [helpers URLByAppendingPathComponent:@"okdiskd"].path;
    NSString *cDaemon = [helpers URLByAppendingPathComponent:@"okdisk-native"].path;
    BOOL hasGo = [fm isExecutableFileAtPath:goDaemon];
    BOOL hasC = [fm isExecutableFileAtPath:cDaemon];
    if (!hasGo && !hasC) {
        *error = @"Incomplete Server bundle (okdiskd and okdisk-native missing)";
        return nil;
    }
    ODBackendMask available = ODBackendMaskNone;
    if (hasGo) {
        available |= ODBackendMaskGo;
        [config setCommand:@[goDaemon, @"--cli", cli, @"--state", state,
                             @"--service-dir", serviceDir, @"--admin-port", port]
                forBackend:ODBackendGo];
    }
    if (hasC) {
        available |= ODBackendMaskC;
        [config setCommand:@[cDaemon, @"--cli", cli, @"--state", state,
                             @"--service-dir", serviceDir, @"--admin-port", port]
                forBackend:ODBackendC];
    }
    config.availableBackends = available;
    config.defaultBackend = hasGo ? ODBackendGo : ODBackendC;
    config.command = [config commandForBackend:config.defaultBackend];
    return config;
}
