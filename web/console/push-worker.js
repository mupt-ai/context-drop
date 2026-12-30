// The service worker that shows a notification for each message pushed to this browser (services/server/orgserver/push.go),
// with no page of the console open. A push is {from, text, id}, or {from, open} for a test, whose page proves it came.

self.addEventListener("install", () => self.skipWaiting()); // there is no page to keep an old one for

self.addEventListener("push", (e) => {
  const { from, text, id, open } = e.data.json();
  e.waitUntil(self.registration.showNotification(from, {
    body: open ? "Click to be notified here." : text,
    tag: id, // a message pushed again replaces itself; another test shows as another
    data: open || "/?message=" + id,
  }));
});

self.addEventListener("notificationclick", (e) => {
  e.notification.close();
  e.waitUntil(self.clients.openWindow(e.notification.data));
});
