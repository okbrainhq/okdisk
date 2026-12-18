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
    NSString *daemon = [helpers URLByAppendingPathComponent:@"okdisk-native"].path;
    NSString *cli = [helpers URLByAppendingPathComponent:@"okdiskctl"].path;
    if (![fm isExecutableFileAtPath:daemon] || ![fm isExecutableFileAtPath:cli]) {
        *error = @"Incomplete Server bundle (okdisk-native or okdiskctl missing)";
        return nil;
    }
    config.command = @[daemon, @"--cli", cli, @"--state", state,
                       @"--service-dir", serviceDir, @"--admin-port", port];
    return config;
}
