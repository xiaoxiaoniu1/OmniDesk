import supportAvatar from '../assets/support-avatar.png';
import customerAvatar from '../assets/customer-avatar.png';
import staffAvatar from '../assets/staff-avatar.svg';

function swatch(label: string, bg: string) {
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="640" height="360"><rect width="640" height="360" fill="${bg}"/><text x="320" y="198" text-anchor="middle" fill="#ffffff" font-size="42" font-family="sans-serif">${label}</text></svg>`;
  return `data:image/svg+xml;charset=UTF-8,${encodeURIComponent(svg)}`;
}

export const shirtImage = swatch('T恤', '#3b6fd8');
export const cupImage = swatch('水杯', '#0f9b8e');
export const packageImage = swatch('包裹', '#6d5ef5');
export const avatarBot = supportAvatar;
export const avatarStaff = staffAvatar;
export const avatarUser = customerAvatar;

export function richText(text: string) {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/\n/g, '<br/>');
}
