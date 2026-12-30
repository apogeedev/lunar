#include <stdbool.h>
#include <stdint.h>

// Makes every window ask lunarDecideNavigation before it loads anything. Call it
// before the first window exists. False means that the guard is not in place.
bool lunarInstallNavigationGuard(void);

// Makes the app ignore a Quit that comes while it is already quitting.
void lunarInstallQuitGuard(void);

bool lunarIsMainThread(void);

// Runs the main run loop for up to the given time. Main thread only.
void lunarTurnMainLoop(double seconds);

// Cancels the folder panel attached to an NSWindow, if there is one. Main
// thread only.
void lunarDismissFolderPanel(void *window);

// Shows an error and waits until it is dismissed. Any thread.
void lunarShowError(const char *title, const char *message);

// Asks whether to quit although the given failure to save. Main thread only.
// lunarQuit meanwhile answers yes.
bool lunarAskQuitAnyway(const char *failure);

// Quits as the menu does, without waiting. Any thread, once the app runs.
void lunarQuit(void);

// Keeps App Nap away until the process ends.
void lunarStayAwake(void);

// Calls lunarHost[name]() in the page and reports to lunarPageAnswered, once and
// on the main thread, when its promise is settled. Any thread, once the app runs.
void lunarCallPage(const char *name, uintptr_t handle);

// Calls lunarHost[name](...args) in the page, args being a JSON array, and
// reports as lunarCallPage does. Without lunarHost, if required, it reports the
// failure "lunar:not-ready". Any thread, once the app runs.
void lunarCallPageWith(const char *name, const char *args, bool required, uintptr_t handle);

// Notifications. A process that is no app bundle has none.
bool lunarNotificationsSupported(void);

// Sends clicks on Lunar's notifications to lunarProfileNotificationClicked. Call it
// before the app has finished launching, so that a click that launched it counts.
void lunarInstallNotificationDelegate(void);

// Each reports once to lunarNotificationAnswered, on any thread, with the
// permission (0 undecided, 1 granted, 2 denied) or a failure.
void lunarNotificationPermission(uintptr_t handle);
void lunarRequestNotifications(uintptr_t handle);
// The banner shows title, subtitle (the profile's name; none if empty) and body.
// A click reports profile, card and run to lunarProfileNotificationClicked.
void lunarDeliverNotification(const char *identifier, const char *title, const char *subtitle, const char *body,
                              const char *profile, const char *card, const char *run, uintptr_t handle);
// Removes the notifications, delivered or pending, of the profile with the ID,
// including those of a build that put the ID in front of the card.
void lunarWithdrawNotifications(const char *profile);

// Reports to lunarForegroundAnswered, on the main thread, whether Lunar is the
// active app with its window on screen. Any thread, once the app runs.
void lunarAskForeground(uintptr_t handle);

void lunarScheduleRestart(uintptr_t handle);
void lunarTerminateNow(void);
