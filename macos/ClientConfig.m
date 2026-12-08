#import "AppConfigInternal.h"

ODConfig *ODClientConfig(NSBundle *bundle, NSArray<NSString *> *arguments, NSString **error) {
    ODConfig *config = [ODConfig parseArguments:arguments defaultPort:8772 applicationName:@"OKDisk Client"
                                        python:NULL error:error];
    if (!config) return nil;
    NSURL *helpers = ODHelpersURL(bundle);
    NSString *port = [@(config.port) stringValue];
    NSString *state = [config.root URLByAppendingPathComponent:@"state" isDirectory:YES].path;
    NSFileManager *fm = NSFileManager.defaultManager;
    NSString *client = [helpers URLByAppendingPathComponent:@"okdisk-client"].path;
    if (![fm isExecutableFileAtPath:client]) {
        *error = @"Incomplete Client bundle (okdisk-client missing)"; return nil;
    }
    config.command = @[client, @"--port", port, @"--state", state];
    return config;
}
