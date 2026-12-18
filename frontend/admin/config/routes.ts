export default [
  {
    path: '/user',
    layout: false,
    routes: [
      {
        name: '登录',
        path: '/user/login',
        component: './user/login',
      },
    ],
  },
  {
    name: '客服面板',
    icon: 'customerService',
    path: '/workspace',
    component: './workspace',
  },
  {
    name: '在线咨询',
    icon: 'comment',
    path: '/consult',
    routes: [
      {
        path: '/consult',
        redirect: '/consult/list',
      },
      {
        name: '咨询列表',
        path: '/consult/list',
        component: './consult/list',
      },
      {
        name: '会话列表',
        path: '/consult/sessions',
        component: './consult/sessions',
      },
      {
        name: 'AI会话列表',
        path: '/consult/ai',
        component: './consult/ai',
      },
    ],
  },
  {
    name: '工单管理',
    icon: 'solution',
    path: '/ticket',
    component: './ticket',
  },
  {
    name: '客服管理',
    icon: 'team',
    path: '/staff',
    access: 'canAdmin',
    routes: [
      {
        path: '/staff',
        redirect: '/staff/agents',
      },
      {
        name: '客服人员',
        icon: 'user',
        path: '/staff/agents',
        component: './staff/agents',
      },
    ],
  },
  {
    name: '会话管理',
    icon: 'message',
    path: '/config',
    access: 'canAdmin',
    routes: [
      {
        path: '/config',
        redirect: '/config/dialog',
      },
      {
        name: '对话管理',
        path: '/config/dialog',
        component: './config/dialog',
      },
      {
        name: '欢迎语管理',
        path: '/config/welcome',
        component: './config/welcome',
      },
    ],
  },
  {
    name: '知识管理',
    icon: 'read',
    path: '/knowledge',
    access: 'canAdmin',
    routes: [
      {
        path: '/knowledge',
        redirect: '/knowledge/faq',
      },
      {
        name: 'FAQ 管理',
        icon: 'questionCircle',
        path: '/knowledge/faq',
        component: './faq',
      },
      {
        name: 'RAG 管理',
        icon: 'database',
        path: '/knowledge/rag',
        component: './rag',
      },
    ],
  },
  {
    path: '/faq',
    redirect: '/knowledge/faq',
  },
  {
    path: '/rag',
    redirect: '/knowledge/rag',
  },
  {
    name: '可观测性',
    icon: 'eye',
    path: '/observability',
    access: 'canAdmin',
    routes: [
      {
        path: '/observability',
        redirect: '/observability/rag-eval',
      },
      {
        name: 'RAG 评测',
        icon: 'lineChart',
        path: '/observability/rag-eval',
        component: './observability/rag-eval',
      },
    ],
  },
  {
    name: '系统管理',
    icon: 'setting',
    path: '/system',
    access: 'canAdmin',
    routes: [
      {
        path: '/system',
        redirect: '/system/schedule',
      },
      {
        name: '定时任务',
        path: '/system/schedule',
        component: './system/schedule',
      },
      {
        name: 'Prompt 管理',
        path: '/system/prompts',
        component: './system/prompts',
      },
    ],
  },
  {
    path: '/',
    redirect: '/workspace',
  },
  {
    component: './exception/404',
    layout: false,
    path: './*',
  },
];
