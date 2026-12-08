// WebKit runs the same black-box UI flow against the real admin and the embedded client.
#import <AppKit/AppKit.h>
#import <WebKit/WebKit.h>

@interface Browser : NSObject <WKNavigationDelegate>
@property BOOL loaded;
@property BOOL failed;
@end
@implementation Browser
- (void)webView:(WKWebView *)webView didFinishNavigation:(WKNavigation *)navigation {
    (void)webView; (void)navigation;
    self.loaded = YES;
}
- (void)webView:(WKWebView *)webView didFailProvisionalNavigation:(WKNavigation *)navigation withError:(NSError *)error {
    (void)webView; (void)navigation;
    self.failed = YES;
    fprintf(stderr, "%s\n", error.description.UTF8String);
}
@end

static void pump(void) {
    [NSRunLoop.currentRunLoop runUntilDate:[NSDate dateWithTimeIntervalSinceNow:0.02]];
}

int main(int argc, const char **argv) {
    if (argc != 4) return 2; // page, mode, flow script
    @autoreleasepool {
        [NSApplication sharedApplication];
        NSError *readError = nil;
        NSString *script = [NSString stringWithContentsOfFile:@(argv[3]) encoding:NSUTF8StringEncoding error:&readError];
        if (!script) { fprintf(stderr, "%s\n", readError.description.UTF8String); return 2; }
        WKWebViewConfiguration *config = [WKWebViewConfiguration new];
        config.websiteDataStore = WKWebsiteDataStore.nonPersistentDataStore;
        WKWebView *web = [[WKWebView alloc] initWithFrame:NSMakeRect(0, 0, 1200, 800) configuration:config];
        Browser *delegate = [Browser new];
        web.navigationDelegate = delegate;
        [web loadRequest:[NSURLRequest requestWithURL:[NSURL URLWithString:@(argv[1])]]];
        NSTimeInterval deadline = NSProcessInfo.processInfo.systemUptime + 8;
        while (!delegate.loaded && !delegate.failed && NSProcessInfo.processInfo.systemUptime < deadline) pump();
        if (!delegate.loaded) { fprintf(stderr, "Page did not load\n"); return 1; }
        __block BOOL done = NO;
        __block NSString *report = nil;
        __block NSError *error = nil;
        [web callAsyncJavaScript:script arguments:@{@"mode": @(argv[2])} inFrame:nil inContentWorld:WKContentWorld.pageWorld
              completionHandler:^(id value, NSError *err) { report = value; error = err; done = YES; }];
        deadline = NSProcessInfo.processInfo.systemUptime + 60;
        while (!done && NSProcessInfo.processInfo.systemUptime < deadline) pump();
        if (![report isKindOfClass:NSString.class]) {
            fprintf(stderr, "%s\n", error ? error.description.UTF8String : "Flow did not return a report");
            return 1;
        }
        puts(report.UTF8String);
        return 0;
    }
}
