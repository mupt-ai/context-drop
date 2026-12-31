// Changing the icon of one of the org's apps at its provider, which keeps it.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { outLink, working } from "../components/controls.js";
import { ICON_SIDES, pickPhoto } from "../components/photo-picker.js";
import { sentence } from "../format.js";
import { inOrg } from "../session.js";

// changeAppIcon has the person pick and crop a picture, and sends it as the icon of app, by its ID at the
// connection; done is given the picture once it is. What went wrong shows in error; where the provider
// won't take an icon from the server, with a link to change it by hand on the app's own page there.
export function changeAppIcon(from, connection, app, page, error, done) {
  const path = inOrg("connections/" + encodeURIComponent(connection.name) + "/apps/" + encodeURIComponent(app) + "/icon");
  pickPhoto(from, (picture) => working(from, async () => {
    error.hidden = true;
    let sent;
    try {
      sent = await picture();
      await api("PUT", path, sent);
    } catch (e) {
      const byHand = e.code === "refused" && page;
      error.replaceChildren(el("span", {}, sentence(e.message) + (byHand ? " Change it on the app's page in " + connection.title + " instead." : "")));
      if (byHand) error.append(outLink("btn outline sm", page, "Change Icon in " + connection.title));
      error.hidden = false;
      return;
    }
    done(sent);
  }), { sides: ICON_SIDES });
}
