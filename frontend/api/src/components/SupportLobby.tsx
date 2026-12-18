import { Bubble } from '@chatui/core';
import { useState } from 'react';
import './support-lobby.css';

type SupportIconKind = 'assistant' | 'knowledge' | 'headset' | 'history' | 'check';

const FEATURES: Array<{
  id: string;
  label: string;
  icon: SupportIconKind;
  title: string;
  description: string;
  question: string;
  reply: string;
  steps: [string, string, string];
  details: [string, string, string];
  note: string;
}> = [
  {
    id: 'answers',
    label: '智能问答',
    icon: 'assistant',
    title: '把问题交给智能客服',
    description: '从一句提问开始，获得清晰解答，让每一次咨询都有回应。',
    question: '我遇到问题了，应该从哪里开始？',
    reply: '先说说你想做什么、卡在哪一步。如果有报错，也可以把提示发给我，我帮你一起排查。',
    steps: ['描述问题', '理解需求', '给出解答'],
    details: ['说说遇到的情况', '理解你想解决的事', '获得清晰的建议'],
    note: '随时提问，轻松沟通',
  },
  {
    id: 'knowledge',
    label: '知识库解答',
    icon: 'knowledge',
    title: '需要的答案，就在这里',
    description: '结合知识库查找相关资料，帮助你更快理解功能与操作。',
    question: '想找某个功能的使用方法？',
    reply: '告诉我功能名称和你想完成的操作，我可以帮你查找相关的帮助文档。',
    steps: ['说明需求', '查找资料', '整理步骤'],
    details: ['告诉我功能名称', '查找相关帮助文档', '按步骤完成操作'],
    note: '答案有依据，操作更清楚',
  },
  {
    id: 'handoff',
    label: '人工协助',
    icon: 'headset',
    title: '复杂的问题，也有人接住',
    description: '需要进一步协助时，可以转接人工客服，已有对话会一起带过去。',
    question: '这个问题可以帮我转接人工吗？',
    reply: '可以在对话里申请转人工。客服接入后能看到这段对话，你不用再说一遍。',
    steps: ['发起转接', '等待接入', '继续沟通'],
    details: ['在对话中申请人工', '将已有记录带过去', '由客服继续协助'],
    note: '智能与人工，自然衔接',
  },
  {
    id: 'history',
    label: '会话留存',
    icon: 'history',
    title: '接着聊，无需重新开始',
    description: '历史消息保留在同一段对话中，随时回看问题与解答。',
    question: '之前的沟通内容还能找到吗？',
    reply: '可以。回到同一段对话，向上滑动就能查看之前的问题和解答。',
    steps: ['保留消息', '回看记录', '继续对话'],
    details: ['问题与解答一起留存', '向上查看历史消息', '接着上次的进度聊'],
    note: '对话有记录，服务有延续',
  },
];

/** 介绍页的装饰与客服入口图标，不参与聊天协议或业务调用。 */
function SupportIcon({ kind }: { kind: SupportIconKind }) {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" focusable="false">
      {kind === 'assistant' && <path d="m12 3 2.5 6.5L21 12l-6.5 2.5L12 21l-2.5-6.5L3 12l6.5-2.5L12 3ZM20 3v4m-2-2h4" />}
      {kind === 'knowledge' && (
        <>
          <path d="M12 5.5C9 3.5 5.5 3.5 2.5 5v14c3-1.5 6.5-1.5 9.5.5 3-2 6.5-2 9.5-.5V5C18.5 3.5 15 3.5 12 5.5ZM12 5.5v14" />
          <path d="M6 8.5c1-.2 2-.1 3 .3M6 12c1-.2 2-.1 3 .3m6-3.5c1-.4 2-.5 3-.3m-3 3.8c1-.4 2-.5 3-.3" />
        </>
      )}
      {kind === 'headset' && (
        <>
          <path d="M4 13v-2a8 8 0 0 1 16 0v2M20 17v1a3 3 0 0 1-3 3h-3" />
          <rect x="3" y="11" width="4" height="7" rx="2" />
          <rect x="17" y="11" width="4" height="7" rx="2" />
          <path d="M10 21h4" />
        </>
      )}
      {kind === 'history' && (
        <>
          <path d="M3.5 8A9 9 0 1 1 3 15M3 3v5h5" />
          <path d="M12 7v5l3 2" />
        </>
      )}
      {kind === 'check' && (
        <>
          <circle cx="12" cy="12" r="9" />
          <path d="m8 12 2.5 2.5L16 9" />
        </>
      )}
    </svg>
  );
}

/** 登录后的智能客服介绍页；只切换能力介绍，客服入口沿用现有会话流程。 */
export function SupportLobby({ onEnter }: { onEnter: () => void }) {
  const [activeIndex, setActiveIndex] = useState(0);
  const feature = FEATURES[activeIndex];

  return (
    <main className="support-lobby" aria-labelledby="support-lobby-title">
      <div className="support-lobby__content">
        <header className="support-lobby__topbar">
          <span className="support-lobby__brand">OmniDesk</span>
          <span className="support-lobby__caption">客户服务中心</span>
        </header>

        <section className="support-lobby__intro">
          <h1 id="support-lobby-title"><span>让每个问题，</span><span>都有回应</span></h1>
          <p>智能解答、知识库检索与人工协助，让每一次沟通更简单。</p>
          <nav className="support-lobby__features" aria-label="智能客服能力">
            {FEATURES.map((item, index) => (
              <button key={item.id} type="button" aria-pressed={activeIndex === index} aria-controls="support-feature support-conversation" onClick={() => setActiveIndex(index)}>
                {item.label}
              </button>
            ))}
          </nav>
        </section>

        <div className="support-lobby__showcase">
          <div className="support-lobby__carousel">
            <section id="support-feature" className="support-lobby__card" aria-labelledby="support-feature-title" aria-live="polite" aria-atomic="true">
              <div key={feature.id} className="support-lobby__card-content">
                <div className="support-lobby__eyebrow"><SupportIcon kind={feature.icon} /><span>{feature.label}</span></div>
                <h2 id="support-feature-title">{feature.title}</h2>
                <p className="support-lobby__description">{feature.description}</p>

                <figure className="support-lobby__preview" aria-label="服务流程示意">
                  <figcaption className="support-lobby__preview-label"><span>一次咨询，三步轻松完成</span><span>服务流程</span></figcaption>
                  <div className="support-lobby__question">
                    <SupportIcon kind="headset" />
                    <p><strong>从你的问题开始</strong></p>
                  </div>
                  <div className="support-lobby__connector" aria-hidden="true" />
                  <ol className="support-lobby__steps" aria-label="服务流程">
                    {feature.steps.map((step, index) => (
                      <li key={step}><span>{index + 1}</span><strong>{step}</strong><small>{feature.details[index]}</small></li>
                    ))}
                  </ol>
                  <div className="support-lobby__connector" aria-hidden="true" />
                  <p className="support-lobby__result"><SupportIcon kind="check" />{feature.note}</p>
                </figure>
              </div>
            </section>

            <nav className="support-lobby__pagination" aria-label="切换能力介绍">
              {FEATURES.map((item, index) => (
                <button key={item.id} className="support-lobby__dot" type="button" aria-label={`查看${item.label}`} aria-pressed={activeIndex === index} aria-controls="support-feature support-conversation" onClick={() => setActiveIndex(index)} />
              ))}
            </nav>
          </div>

          <aside id="support-conversation" className="support-lobby__conversation" aria-labelledby="support-conversation-title">
            <div className="support-lobby__conversation-header">
              <span className="support-lobby__conversation-mark"><SupportIcon kind="headset" /></span>
              <h2 id="support-conversation-title">对话预览</h2>
            </div>
            <div className="support-lobby__conversation-thread">
              {FEATURES.map((item, index) => (
                <div key={item.id} className="support-lobby__conversation-example" aria-hidden={index !== activeIndex}>
                  <div className="support-lobby__message support-lobby__message--user">
                    <span className="support-lobby__message-label">你</span>
                    <Bubble content={item.question} />
                  </div>
                  <div className="support-lobby__message support-lobby__message--assistant">
                    <span className="support-lobby__message-label">智能客服</span>
                    <Bubble content={item.reply} />
                  </div>
                </div>
              ))}
            </div>
          </aside>
        </div>
      </div>

      <button type="button" className="support-lobby__assist" onClick={onEnter}>
        <SupportIcon kind="headset" />
        <span>联系客服</span>
      </button>
    </main>
  );
}
