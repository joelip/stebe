// UIKit overrides for the headless host.
//
// Animated navigation transitions never complete in a Catalyst window that is not ordered on screen:
// `transitionCoordinator` stays set and the outgoing bar items stay visible. Forcing `animated:NO`
// makes them finish synchronously.

#import <Network/Network.h>
#import <QuartzCore/QuartzCore.h>
#import <dlfcn.h>
#import <UIKit/UIKit.h>
#import <objc/runtime.h>

static void stebe_replace(Class cls, SEL selector, id (^makeBlock)(IMP original)) {
    Method method = cls == Nil ? NULL : class_getInstanceMethod(cls, selector);
    if (method == NULL) return;
    IMP original = method_getImplementation(method);
    method_setImplementation(method, imp_implementationWithBlock(makeBlock(original)));
}

/// Screens that iOS draws in another process. Catalyst replaces them with Mac panels, which a hidden window
/// cannot show, so they are reported instead of presented.
static NSString *stebe_system_screen_name(UIViewController *controller) {
    static NSDictionary<NSString *, NSString *> *names;
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        names = @{
            @"UIActivityViewController": @"share sheet", @"PHPickerViewController": @"photo picker",
            @"UIImagePickerController": @"image picker", @"UIDocumentPickerViewController": @"document picker",
            @"SFSafariViewController": @"in-app browser", @"MFMailComposeViewController": @"mail composer",
            @"MFMessageComposeViewController": @"message composer", @"SKStoreProductViewController": @"App Store page",
            @"CNContactPickerViewController": @"contact picker", @"PKPaymentAuthorizationViewController": @"Apple Pay sheet",
        };
    });
    for (NSString *className in names) {
        Class cls = NSClassFromString(className);
        if (cls != Nil && [controller isKindOfClass:cls]) return names[className];
    }
    return nil;
}

static NSString *g_system_screen;

/// Returns the system screen that the app tried to show since the last call, or NULL. The caller frees it.
char *stebe_take_system_screen(void) {
    char *name = g_system_screen == nil ? NULL : strdup(g_system_screen.UTF8String);
    g_system_screen = nil;
    return name;
}

void stebe_install_non_animated_transitions(void) {
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        Class nav = UINavigationController.class;
        SEL push = @selector(pushViewController:animated:);
        stebe_replace(nav, push, ^id(IMP original) {
            return ^(id receiver, UIViewController *controller, BOOL animated) {
                ((void (*)(id, SEL, id, BOOL))original)(receiver, push, controller, NO);
            };
        });
        SEL set = @selector(setViewControllers:animated:);
        stebe_replace(nav, set, ^id(IMP original) {
            return ^(id receiver, NSArray *controllers, BOOL animated) {
                ((void (*)(id, SEL, id, BOOL))original)(receiver, set, controllers, NO);
            };
        });
        SEL popTo = @selector(popToViewController:animated:);
        stebe_replace(nav, popTo, ^id(IMP original) {
            return ^id(id receiver, UIViewController *controller, BOOL animated) {
                return ((id (*)(id, SEL, id, BOOL))original)(receiver, popTo, controller, NO);
            };
        });
        SEL pops[] = {@selector(popViewControllerAnimated:), @selector(popToRootViewControllerAnimated:)};
        for (int i = 0; i < 2; i++) {
            SEL pop = pops[i];
            stebe_replace(nav, pop, ^id(IMP original) {
                return ^id(id receiver, BOOL animated) {
                    return ((id (*)(id, SEL, BOOL))original)(receiver, pop, NO);
                };
            });
        }
        SEL present = @selector(presentViewController:animated:completion:);
        stebe_replace(UIViewController.class, present, ^id(IMP original) {
            return ^(id receiver, UIViewController *controller, BOOL animated, void (^completion)(void)) {
                NSString *systemScreen = stebe_system_screen_name(controller);
                if (systemScreen != nil) {
                    g_system_screen = systemScreen;
                    if (completion != nil) completion();
                    return;
                }
                ((void (*)(id, SEL, id, BOOL, id))original)(receiver, present, controller, NO, completion);
            };
        });
        // Everything else that another process draws, such as a photo picker embedded in a SwiftUI sheet. The request
        // raises an exception here because the idiom is overridden. Without it, that part of the screen stays empty.
        stebe_replace(NSClassFromString(@"_UIRemoteViewControllerConnectionRequest"), NSSelectorFromString(@"_sendServiceViewControllerRequest"), ^id(IMP original) {
            return ^(id receiver) {
                if (g_system_screen == nil) g_system_screen = @"screen of another process, such as a photo picker";
            };
        });
        // Catalyst shows alerts as native Mac alerts, outside the app's window. Without this bridge UIKit draws them.
        stebe_replace(UIAlertController.class, NSSelectorFromString(@"_bridgeAlertToHostIfPossibleOnWindow:"), ^id(IMP original) {
            return ^BOOL(id receiver, id window) { return NO; };
        });
        stebe_replace(UIAlertController.class, NSSelectorFromString(@"_createBridgedAlertOrDefer"), ^id(IMP original) {
            return ^BOOL(id receiver) { return NO; };
        });
        stebe_replace(UIAlertController.class, NSSelectorFromString(@"_hideForMacCatalyst"), ^id(IMP original) {
            return ^(id receiver) {};
        });
        SEL dismiss = @selector(dismissViewControllerAnimated:completion:);
        stebe_replace(UIViewController.class, dismiss, ^id(IMP original) {
            return ^(id receiver, BOOL animated, id completion) {
                ((void (*)(id, SEL, BOOL, id))original)(receiver, dismiss, NO, completion);
            };
        });
    });
}

// Catalyst shows menus with AppKit, on the user's screen, in an event loop that never ends in a hidden host.
// The menu is kept instead, so the explorer can go through its items.

static UIMenu *g_opened_menu;

/// Returns the menu that the app opened since the last call, or nil.
UIMenu *stebe_take_opened_menu(void) NS_RETURNS_RETAINED;
UIMenu *stebe_take_opened_menu(void) {
    UIMenu *menu = g_opened_menu;
    g_opened_menu = nil;
    return menu;
}

void stebe_capture_menus(void) {
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        SEL build = NSSelectorFromString(@"buildAndShowContextMenu:inView:locationInOwningView:context:didCloseBlock:");
        stebe_replace(NSClassFromString(@"_UIMenuBarController"), build, ^id(IMP original) {
            return ^(id receiver, id menu, id view, CGPoint location, id context, id didClose) {
                if ([menu isKindOfClass:UIMenu.class]) g_opened_menu = menu;
                ((void (*)(id, SEL, id, id, CGPoint, id, id))original)(receiver, build, menu, view, location, context, didClose);
            };
        });
        SEL show = NSSelectorFromString(@"_showContextMenu:view:inWindow:atLocationInWindow:activityItemsConfiguration:style:willCloseBlock:didCloseBlock:");
        stebe_replace(NSClassFromString(@"_UIMenuBarController"), show, ^id(IMP original) {
            return ^(id receiver, id menu, id view, id window, CGPoint location, id configuration, id style, dispatch_block_t willClose, dispatch_block_t didClose) {
                if (willClose != nil) willClose();
                if (didClose != nil) didClose();
            };
        });
        // Whatever still gets here must not appear on the user's screen.
        SEL present = NSSelectorFromString(@"presentPopup:fromView:withContext:animated:async:completionBlock:");
        Class menuImpl = NSClassFromString(@"NSContextMenuImpl");
        if (menuImpl != Nil) {
            stebe_replace(object_getClass(menuImpl), present, ^id(IMP original) {
                return ^(id receiver, id menu, id view, id context, BOOL animated, BOOL async, id completion) {};
            });
        }
    });
}

static CGRect g_phone_bounds = {{0, 0}, {402, 874}};

void stebe_set_phone_bounds(double width, double height) {
    g_phone_bounds = CGRectMake(0, 0, width, height);
}

/// Apps that read `UIScreen.main.bounds` or the idiom directly should see the simulated phone or iPad.
void stebe_install_phone_environment(void) {
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        const char *device = getenv("STEBE_DEVICE");
        BOOL isIpad = device != NULL && strcmp(device, "ipad") == 0;
        if (isIpad) g_phone_bounds = CGRectMake(0, 0, 834, 1210);
        stebe_replace(UIScreen.class, @selector(bounds), ^id(IMP original) {
            return ^CGRect(id receiver) { return g_phone_bounds; };
        });
        stebe_replace(UIDevice.class, @selector(userInterfaceIdiom), ^id(IMP original) {
            return ^UIUserInterfaceIdiom(id receiver) { return isIpad ? UIUserInterfaceIdiomPad : UIUserInterfaceIdiomPhone; };
        });
    });
}

// The host sandbox blocks this process, but `nsurlsessiond` and WebKit's network process make requests for it.

/// Background sessions run in `nsurlsessiond`. An in-process session fails the same way as being offline.
void stebe_install_network_isolation(void) {
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        Method method = class_getClassMethod(NSURLSessionConfiguration.class, @selector(backgroundSessionConfigurationWithIdentifier:));
        method_setImplementation(method, imp_implementationWithBlock(^id(id receiver, NSString *identifier) {
            return NSURLSessionConfiguration.ephemeralSessionConfiguration;
        }));
    });
}

/// Sends web views to a proxy that does not exist. Local HTML strings and bundled files still load.
void stebe_isolate_webkit_if_loaded(void) {
    static BOOL done = NO;
    Class webView = NSClassFromString(@"WKWebView");
    if (done || webView == Nil) return;
    done = YES;
    SEL create = NSSelectorFromString(@"initWithFrame:configuration:");
    Method method = class_getInstanceMethod(webView, create);
    typedef id (*Original)(id, SEL, CGRect, id) __attribute__((ns_returns_retained));
    Original original = (Original)method_getImplementation(method);
    method_setImplementation(method, imp_implementationWithBlock(^id __attribute__((ns_returns_retained)) (id __unsafe_unretained receiver, CGRect frame, id configuration) {
        nw_proxy_config_t proxy = nw_proxy_config_create_http_connect(nw_endpoint_create_host("127.0.0.1", "9"), NULL);
        nw_proxy_config_set_failover_allowed(proxy, false);
        [[configuration valueForKey:@"websiteDataStore"] setValue:@[proxy] forKey:@"proxyConfigurations"];
        return original(receiver, create, frame, configuration);
    }));
}

// The injected host shows an app's root view controller in Stebe's own window. The app keeps its window and
// often swaps the root later (login to home, onboarding to home), so those windows forward to the stage.

static NSHashTable<UIWindow *> *g_app_windows;
static __weak UIWindow *g_stage_window;

void stebe_forward_window_roots(NSArray<UIWindow *> *windows, UIWindow *stage) {
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        SEL set = @selector(setRootViewController:), get = @selector(rootViewController);
        stebe_replace(UIWindow.class, set, ^id(IMP original) {
            return ^(UIWindow *window, UIViewController *controller) {
                UIWindow *target = [g_app_windows containsObject:window] && g_stage_window != nil ? g_stage_window : window;
                ((void (*)(id, SEL, id))original)(target, set, controller);
            };
        });
        stebe_replace(UIWindow.class, get, ^id(IMP original) {
            return ^UIViewController *(UIWindow *window) {
                UIWindow *target = [g_app_windows containsObject:window] && g_stage_window != nil ? g_stage_window : window;
                return ((id (*)(id, SEL))original)(target, get);
            };
        });
    });
    g_stage_window = stage;
    g_app_windows = [NSHashTable weakObjectsHashTable];
    for (UIWindow *window in windows) [g_app_windows addObject:window];
}

// Display links that app code runs. Spring libraries and hand-written animations use them, and Core
// Animation knows nothing about those, so the settler asks here whether one is still running.

static NSHashTable<CADisplayLink *> *g_app_links;
static NSMutableSet<Class> *g_endless_link_targets;
static const void *kLinkTargetKey = &kLinkTargetKey;

// UIUpdateLink (iOS 18) is the modern form of the same thing. It only ticks when UIKit updates the screen,
// which never happens by itself in a hidden window.
static NSHashTable *g_app_update_links;
static NSHashTable *g_endless_update_links;

static BOOL stebe_is_app_image(const char *image) {
    return image != NULL && [@(image) hasPrefix:NSBundle.mainBundle.bundlePath];
}

void stebe_install_display_link_tracking(void) {
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        g_app_links = [NSHashTable weakObjectsHashTable];
        g_endless_link_targets = [NSMutableSet set];
        g_app_update_links = [NSHashTable weakObjectsHashTable];
        g_endless_update_links = [NSHashTable weakObjectsHashTable];
        Class updateLink = NSClassFromString(@"UIUpdateLink");
        SEL enable = @selector(setEnabled:);
        if (updateLink != Nil) {
            stebe_replace(updateLink, enable, ^id(IMP original) {
                return ^(id link, BOOL enabled) {
                    Dl_info caller;
                    if (!enabled) {
                        [g_app_update_links removeObject:link];
                    } else if (dladdr(__builtin_return_address(0), &caller) != 0 && stebe_is_app_image(caller.dli_fname)) {
                        [g_app_update_links addObject:link];
                    }
                    ((void (*)(id, SEL, BOOL))original)(link, enable, enabled);
                };
            });
        }
        SEL create = @selector(displayLinkWithTarget:selector:);
        stebe_replace(object_getClass(CADisplayLink.class), create, ^id(IMP original) {
            return ^CADisplayLink *(id receiver, id target, SEL action) {
                CADisplayLink *link = ((id (*)(id, SEL, id, SEL))original)(receiver, create, target, action);
                Class targetClass = object_getClass(target);
                if (link != nil && stebe_is_app_image(class_getImageName(targetClass))) {
                    objc_setAssociatedObject(link, kLinkTargetKey, targetClass, OBJC_ASSOCIATION_RETAIN);
                }
                return link;
            };
        });
        SEL add = @selector(addToRunLoop:forMode:);
        stebe_replace(CADisplayLink.class, add, ^id(IMP original) {
            return ^(CADisplayLink *link, NSRunLoop *loop, NSRunLoopMode mode) {
                if (NSThread.isMainThread && objc_getAssociatedObject(link, kLinkTargetKey) != nil) [g_app_links addObject:link];
                ((void (*)(id, SEL, id, id))original)(link, add, loop, mode);
            };
        });
        SEL invalidate = @selector(invalidate);
        stebe_replace(CADisplayLink.class, invalidate, ^id(IMP original) {
            return ^(CADisplayLink *link) {
                if (NSThread.isMainThread) [g_app_links removeObject:link];
                ((void (*)(id, SEL))original)(link, invalidate);
            };
        });
    });
}

bool stebe_has_running_app_display_link(void) {
    for (CADisplayLink *link in g_app_links) {
        if (!link.paused && ![g_endless_link_targets containsObject:objc_getAssociatedObject(link, kLinkTargetKey)]) return true;
    }
    return false;
}

bool stebe_has_running_app_update_link(void) {
    for (id link in g_app_update_links) {
        if ([[link valueForKey:@"requiresContinuousUpdates"] boolValue] && ![g_endless_update_links containsObject:link]) return true;
    }
    return false;
}

/// Clocks, games and shimmer effects never stop. Stop waiting for links that outlasted a whole settle.
void stebe_ignore_running_app_display_links(void) {
    for (CADisplayLink *link in g_app_links) {
        if (!link.paused) [g_endless_link_targets addObject:objc_getAssociatedObject(link, kLinkTargetKey)];
    }
    for (id link in g_app_update_links) [g_endless_update_links addObject:link];
}
