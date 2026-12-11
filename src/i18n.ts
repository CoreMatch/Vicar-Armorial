import i18n from '../../../../i18n';
import en from './locales/en.json';
import zhCN from './locales/zh-CN.json';

export const namespace = 'sdk-vicar';

i18n.addResourceBundle('en', namespace, en);
i18n.addResourceBundle('zh-CN', namespace, zhCN);
