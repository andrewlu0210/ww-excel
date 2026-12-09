// 儲存格格式視窗的色彩控制項查找：fb68d39 起色彩按鈕以 aria-labelledby 命名，
// 「無填滿」改為填滿色盤中的重設項目，因此不能再以按鈕文字查找。

function find<T extends Element>(root: ParentNode, selector: string, name: string): T {
  const el = root.querySelector<T>(selector);
  if (!el) throw Error('Missing ' + name);
  return el;
}

export const fillColorButton = (root: ParentNode) =>
  find<HTMLButtonElement>(root, 'button[aria-labelledby^="fill-color-label"]', '填滿色彩按鈕');

export const borderColorButton = (root: ParentNode) =>
  find<HTMLButtonElement>(root, 'button[aria-labelledby^="border-color-label"]', '線條顏色按鈕');

// pickNoFill 開啟填滿色盤並選擇「無填滿」。
export async function pickNoFill(root: () => ParentNode, step: () => Promise<void>): Promise<void> {
  fillColorButton(root()).click();
  await step();
  find<HTMLButtonElement>(root(), '.palette button.reset', '無填滿').click();
  await step();
}
