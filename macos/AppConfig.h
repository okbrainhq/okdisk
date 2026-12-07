#import <Foundation/Foundation.h>

@interface ODConfig : NSObject
@property(nonatomic, readonly) uint16_t port;
@property(nonatomic, readonly) NSURL *root;
@property(nonatomic, readonly) NSArray<NSString *> *command;
@end

// Arguments exclude argv[0]. Dependencies are resolved from the supplied app bundle.
typedef ODConfig *(*ODConfigFactory)(NSBundle *, NSArray<NSString *> *, NSString **);
ODConfig *ODClientConfig(NSBundle *bundle, NSArray<NSString *> *arguments, NSString **error);
ODConfig *ODServerConfig(NSBundle *bundle, NSArray<NSString *> *arguments, NSString **error);
