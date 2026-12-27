import { $, show } from "../../shared/dom.js";
import { showError, working } from "../components/controls.js";

// changeSetting runs a change made on a settings page from button, then draws it, and reports whether it
// was made. A failure shows in the error box named errorID. A button the change hid, such as Remove once
// there is nothing left to remove, hands the focus to the control named nextID.
export async function changeSetting({ button, errorID, nextID }, change, draw) {
  show(errorID, false);
  const made = await working(button, async () => {
    try {
      await change();
      await draw();
      return true;
    } catch (e) {
      showError($(errorID), e.message);
      return false;
    }
  });
  if (made && button.hidden) $(nextID).focus();
  return made;
}
