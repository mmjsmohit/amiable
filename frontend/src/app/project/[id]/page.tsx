"use client";

import React, { useState, useEffect, useRef } from "react";
import { useParams, useRouter } from "next/navigation";
import { apiUrl } from "../../../lib/api-url";

interface Project {
  id: string;
  title: string;
  initial_prompt: string;
}

interface FileItem {
  path: string;
  is_dir: boolean;
  size: number;
}

interface ChatMessage {
  id: string;
  role: "user" | "assistant" | "tool";
  content: string;
  timestamp: Date;
  statusDetail?: string;
}

export default function ProjectWorkspace() {
  const params = useParams();
  const router = useRouter();
  const projectID = params.id as string;

  const [project, setProject] = useState<Project | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");

  // Sandbox state
  const [session, setSession] = useState<{
    sessionId: string;
    sandboxId: string;
    gatewayUrl: string;
  } | null>(null);
  const [sandboxStatus, setSandboxStatus] = useState("Initializing sandbox...");

  // Workspace readiness is a *separate* signal from having a session. A claimed
  // sandbox is pod-Ready as soon as its agent API answers on port 5000, but its
  // workspace (S3 rehydrate / npm install / Vite on port 3000) is bootstrapped
  // afterwards. Mounting the preview iframe before that finishes gets a hard 502
  // from the router that the iframe never retries, so the preview has to wait for
  // this to become "ready".
  //
  // "failed" is terminal: the sandbox exhausted its bootstrap retries and
  // published bootstrap_error, so polling forever would just hang the UI.
  const [workspaceState, setWorkspaceState] = useState<"pending" | "ready" | "failed">("pending");
  const [workspaceError, setWorkspaceError] = useState("");

  // Bumping retryNonce re-runs the session effect, which restarts the workspace
  // poll (and the heartbeat the terminal-failure path stopped). It is how the
  // Retry button gets back to polling without reloading the page — a reload only
  // resumes the cached session, which does not reissue the bind and so lands
  // straight back on the same terminal failure.
  const [retryNonce, setRetryNonce] = useState(0);
  const [retrying, setRetrying] = useState(false);

  // Files state
  const [files, setFiles] = useState<FileItem[]>([]);
  const [activeFile, setActiveFile] = useState<string | null>(null);
  const [fileContent, setFileContent] = useState("");
  const [fileLoading, setFileLoading] = useState(false);

  // Chat state
  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [inputMessage, setInputMessage] = useState("");
  const [agentStatus, setAgentStatus] = useState<string>("idle");
  const [agentStatusDetail, setAgentStatusDetail] = useState<string>("");
  const [sendingPrompt, setSendingPrompt] = useState(false);

  // Console output state
  const [terminalOutput, setTerminalOutput] = useState<string>("");
  const [showConsole, setShowConsole] = useState(false);

  const wsRef = useRef<WebSocket | null>(null);
  const chatEndRef = useRef<HTMLDivElement | null>(null);

  // Compute router domain from env or default to localhost mapping
  const routerDomain = process.env.NEXT_PUBLIC_ROUTER_DOMAIN || "127.0.0.1.nip.io:8080";
  const isLocal = routerDomain === "localhost";
  const sandboxApiUrl = session ? (isLocal ? "http://localhost:5000" : `http://${session.sandboxId}.5000.${routerDomain}`) : "";
  const previewUrl = session ? (isLocal ? "http://localhost:3000" : `http://${session.sandboxId}.3000.${routerDomain}`) : "";

  // 1. Fetch project info and manage session on mount
  useEffect(() => {
    const token = localStorage.getItem("amiable_token");
    if (!token) {
      router.push("/");
      return;
    }

    fetchProjectInfo(token);
  }, [projectID, router]);

  const fetchProjectInfo = async (token: string) => {
    try {
      const response = await fetch(`${apiUrl}/api/v1/projects/${projectID}`, {
        headers: {
          Authorization: `Bearer ${token}`,
            "X-Auth-Token": token,
        },
      });

      if (!response.ok) {
        throw new Error("Project not found");
      }

      const data = await response.json();
      setProject(data);
      initializeSandboxSession(token, data.id);
    } catch (err: any) {
      setError(err.message || "Failed to load project details");
      setLoading(false);
    }
  };

  const initializeSandboxSession = async (token: string, pId: string) => {
    const cachedSession = localStorage.getItem(`sandbox_session_${pId}`);

    let activeSession = null;
    if (cachedSession) {
      try {
        activeSession = JSON.parse(cachedSession);
      } catch (e) {
        localStorage.removeItem(`sandbox_session_${pId}`);
      }
    }

    try {
      if (activeSession) {
        // Resume session to ensure sandbox is running
        setSandboxStatus("Resuming sandbox session...");
        const response = await fetch(`${apiUrl}/api/sessions/resume`, {
          method: "POST",
          headers: {
            Authorization: `Bearer ${token}`,
            "X-Auth-Token": token,
            "Content-Type": "application/json",
          },
          body: JSON.stringify({ session_id: activeSession.sessionId }),
        });

        if (!response.ok) {
          // Session is invalid/expired in the backend (e.g. backend restarted)
          localStorage.removeItem(`sandbox_session_${pId}`);
          activeSession = null;
        }
      }

      if (!activeSession) {
        // Claim a new sandbox session
        setSandboxStatus("Provisioning a new sandbox pod...");
        const response = await fetch(`${apiUrl}/api/sessions`, {
          method: "POST",
          headers: {
            Authorization: `Bearer ${token}`,
            "X-Auth-Token": token,
            "Content-Type": "application/json",
          },
          body: JSON.stringify({ project_id: pId }),
        });

        if (!response.ok) {
          throw new Error("Failed to provision sandbox");
        }

        const data = await response.json();
        activeSession = {
          sessionId: data.session_id,
          sandboxId: data.sandbox_id,
          gatewayUrl: data.gateway_url,
        };
        localStorage.setItem(`sandbox_session_${pId}`, JSON.stringify(activeSession));
      }

      setSession(activeSession);
      setSandboxStatus("Sandbox ready");
      setLoading(false);
    } catch (err: any) {
      setSandboxStatus("Failed to establish sandbox connection");
      setError("Failed to connect to sandbox runner. Please retry.");
      setLoading(false);
    }
  };

  // fetchWorkspaceState asks the sandbox where its workspace bootstrap has got
  // to. This is the signal the preview and the file tree wait on.
  //
  // /api/v1/status answers even while unbound or bootstrapping (it is the
  // liveness target), and reports a terminal failure as status "failed" plus a
  // bootstrap_error. Treating a terminal failure as distinct from "not yet" is
  // the whole point: otherwise a sandbox whose bootstrap gave up is polled
  // forever and the user just sees a spinner.
  const fetchWorkspaceState = async (): Promise<{
    status: "pending" | "ready" | "failed";
    error?: string;
  }> => {
    if (!sandboxApiUrl) return { status: "pending" };
    try {
      const response = await fetch(`${sandboxApiUrl}/api/v1/status`);
      if (!response.ok) return { status: "pending" };
      const data = await response.json();
      if (data.bootstrap_error || data.status === "failed") {
        return { status: "failed", error: data.bootstrap_error };
      }
      return { status: data.workspace_ready ? "ready" : "pending" };
    } catch {
      // The router answers 502 until the sandbox's Service endpoints settle;
      // that is "not yet", not a failure.
      return { status: "pending" };
    }
  };

  // retryWorkspace asks the primary backend to reissue the signed bind to the
  // sandbox this session already holds.
  //
  // Reloading the page cannot do this. A reload resumes the cached session, which
  // only flips the sandbox's operating mode; the sandbox keeps its project
  // reservation after a failed bootstrap on purpose, and only a repeat bind for
  // that same project re-enters its retry path. Only the backend can send that
  // bind, because it is HMAC-signed with a secret the browser must never see.
  const retryWorkspace = async () => {
    const token = localStorage.getItem("amiable_token");
    if (!token || !session) return;

    setRetrying(true);
    setWorkspaceError("");
    setSandboxStatus("Retrying workspace setup...");
    try {
      const response = await fetch(`${apiUrl}/api/sessions/retry-workspace`, {
        method: "POST",
        headers: {
          Authorization: `Bearer ${token}`,
          "X-Auth-Token": token,
          "Content-Type": "application/json",
        },
        body: JSON.stringify({ session_id: session.sessionId }),
      });

      if (!response.ok) {
        const detail = await response.json().catch(() => ({}));
        throw new Error(detail.error || "The sandbox could not be asked to retry.");
      }

      // Bootstrap has restarted on the same sandbox. Go back to polling; the
      // effect re-runs and reinstates the heartbeat the failure path stopped.
      setWorkspaceState("pending");
      setSandboxStatus("Preparing workspace...");
      setRetryNonce((n) => n + 1);
    } catch (err: any) {
      setWorkspaceState("failed");
      setWorkspaceError(err.message || "The sandbox could not be asked to retry.");
      setSandboxStatus("Workspace setup failed");
    } finally {
      setRetrying(false);
    }
  };

  // 2. Start heartbeat, WebSockets, and fetch files when session is ready
  useEffect(() => {
    if (!session) return;

    // Heartbeat loop
    const token = localStorage.getItem("amiable_token");
    if (!token) return;
    const heartbeatInterval = setInterval(() => {
      fetch(`${apiUrl}/api/sessions/heartbeat`, {
        method: "POST",
        headers: {
          Authorization: `Bearer ${token}`,
            "X-Auth-Token": token,
          "Content-Type": "application/json",
        },
        body: JSON.stringify({ session_id: session.sessionId }),
      });
    }, 30000);

    // A claimed sandbox is Ready as soon as its agent API is listening; its
    // workspace is bootstrapped afterwards (S3 rehydrate / npm install / Vite),
    // during which /api/v1/files answers 503 and nothing is listening on the
    // preview port. Poll until the workspace is serviceable instead of leaving an
    // empty file tree and a permanently broken preview iframe.
    let workspacePoll: ReturnType<typeof setInterval> | undefined;
    let settled = false;
    const settle = () => {
      settled = true;
      if (workspacePoll) {
        clearInterval(workspacePoll);
        workspacePoll = undefined;
      }
    };

    const pollWorkspace = async () => {
      if (settled) return;
      const state = await fetchWorkspaceState();

      if (state.status === "failed") {
        // Terminal: the sandbox gave up after its bootstrap retries, so no
        // amount of further polling will help. Stop, and stop the heartbeat too
        // — keeping a dead sandbox alive only holds a warm pool member.
        settle();
        clearInterval(heartbeatInterval);
        setWorkspaceState("failed");
        setWorkspaceError(state.error || "The sandbox failed to prepare this workspace.");
        setSandboxStatus("Workspace setup failed");
        return;
      }

      if (state.status === "ready") {
        settle();
        await fetchFiles();
        setWorkspaceState("ready");
        setSandboxStatus("Sandbox ready");
        return;
      }

      setSandboxStatus("Preparing workspace...");
    };

    void pollWorkspace().then(() => {
      if (!settled) {
        workspacePoll = setInterval(() => void pollWorkspace(), 5000);
      }
    });

    // WebSocket connection
    const wsUrl = isLocal ? "ws://localhost:5000/api/v1/ws" : `ws://${session.sandboxId}.5000.${routerDomain}/api/v1/ws`;
    slogDebug(`Connecting WebSocket to: ${wsUrl}`);
    const ws = new WebSocket(wsUrl);
    wsRef.current = ws;

    ws.onopen = () => {
      slogDebug("WebSocket connection opened");
    };

    ws.onmessage = (event) => {
      const msg = JSON.parse(event.data);
      handleWebSocketMessage(msg);
    };

    ws.onclose = () => {
      slogDebug("WebSocket connection closed");
    };

    return () => {
      settled = true;
      clearInterval(heartbeatInterval);
      if (workspacePoll) clearInterval(workspacePoll);
      if (wsRef.current) wsRef.current.close();
    };
    // retryNonce is a dependency so a workspace retry re-runs this effect,
    // restarting both the poll and the heartbeat the failure path cleared.
  }, [session, retryNonce]);

  const slogDebug = (logStr: string) => {
    console.log(`[Amiable WS] ${logStr}`);
  };

  const handleWebSocketMessage = (msg: any) => {
    switch (msg.type) {
      case "file_diff":
        // Refresh the file tree
        fetchFiles();
        // If the edited file is currently active, update its content
        if (activeFile && msg.data.path === activeFile) {
          setFileContent(msg.data.content);
        }
        // Log to terminal console
        appendTerminalOutput(`[File Saved] ${msg.data.path}\nOperation: ${msg.data.operation}\nDiff:\n${msg.data.diff}\n`);
        break;
      case "file_delete":
        fetchFiles();
        if (activeFile && msg.data.path === activeFile) {
          setActiveFile(null);
          setFileContent("");
        }
        appendTerminalOutput(`[File Deleted] ${msg.data.path}\n`);
        break;
      case "command_output":
        appendTerminalOutput(msg.data.output);
        break;
      case "agent_status":
        setAgentStatus(msg.data.status);
        setAgentStatusDetail(msg.data.detail || "");
        break;
    }
  };

  const appendTerminalOutput = (text: string) => {
    setTerminalOutput((prev) => prev + text);
  };

  // fetchFiles loads the file tree, returning whether the sandbox workspace was
  // serviceable (a 503 means it is still bootstrapping, so callers may retry).
  const fetchFiles = async (): Promise<boolean> => {
    if (!sandboxApiUrl) return false;
    try {
      const response = await fetch(`${sandboxApiUrl}/api/v1/files`);
      if (response.ok) {
        const data = await response.json();
        setFiles(data || []);
        return true;
      }
      return false;
    } catch (err) {
      console.error("Failed to fetch files", err);
      return false;
    }
  };

  const selectFile = async (filePath: string) => {
    if (!sandboxApiUrl) return;
    setActiveFile(filePath);
    setFileLoading(true);
    try {
      const response = await fetch(`${sandboxApiUrl}/api/v1/files/${filePath}`);
      if (response.ok) {
        const content = await response.text();
        setFileContent(content);
      } else {
        setFileContent("Failed to load file contents.");
      }
    } catch (err) {
      setFileContent("Failed to read file.");
    } finally {
      setFileLoading(false);
    }
  };

  const sendMessage = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!inputMessage || !sandboxApiUrl || sendingPrompt) return;

    const userMsg: ChatMessage = {
      id: Math.random().toString(),
      role: "user",
      content: inputMessage,
      timestamp: new Date(),
    };

    setMessages((prev) => [...prev, userMsg]);
    setInputMessage("");
    setSendingPrompt(true);

    try {
      const response = await fetch(`${sandboxApiUrl}/api/v1/conversation`, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
        },
        body: JSON.stringify({ prompt: userMsg.content }),
      });

      const data = await response.json();

      if (!response.ok) {
        throw new Error(data.error || "Agent execution failed");
      }

      const assistantMsg: ChatMessage = {
        id: Math.random().toString(),
        role: "assistant",
        content: data.response,
        timestamp: new Date(),
      };
      setMessages((prev) => [...prev, assistantMsg]);
    } catch (err: any) {
      const errorMsg: ChatMessage = {
        id: Math.random().toString(),
        role: "assistant",
        content: `Error: ${err.message || "Failed to communicate with sandbox agent."}`,
        timestamp: new Date(),
      };
      setMessages((prev) => [...prev, errorMsg]);
    } finally {
      setSendingPrompt(false);
      setAgentStatus("idle");
      setAgentStatusDetail("");
      // Refresh files just in case
      fetchFiles();
    }
  };

  // Auto-scroll chat history
  useEffect(() => {
    chatEndRef.current?.scrollIntoView({ behavior: "smooth" });
  }, [messages, agentStatusDetail]);

  if (loading) {
    return (
      <div className="auth-container" style={{ flexDirection: "column" }}>
        <h2 style={{ marginBottom: "16px" }}>Opening Project Workspace</h2>
        <div className="pulse-indicator" style={{ width: "24px", height: "24px" }} />
        <p style={{ marginTop: "24px", color: "var(--text-muted)", fontSize: "14px" }}>
          {sandboxStatus}
        </p>
      </div>
    );
  }

  return (
    <div className="editor-container">
      <header className="editor-header">
        <div style={{ display: "flex", alignItems: "center", gap: "16px" }}>
          <button className="btn-secondary" style={{ padding: "6px 12px" }} onClick={() => router.push("/dashboard")}>
            ← Dashboard
          </button>
          <span style={{ fontWeight: 700, fontSize: "16px" }}>{project?.title}</span>
          {workspaceState === "failed" ? (
            <span title={workspaceError} style={{ fontSize: "12px", background: "rgba(239, 68, 68, 0.1)", border: "1px solid rgba(239, 68, 68, 0.25)", color: "#fca5a5", padding: "2px 8px", borderRadius: "12px" }}>
              Workspace Failed
            </span>
          ) : workspaceState === "ready" ? (
            <span style={{ fontSize: "12px", background: "rgba(16, 185, 129, 0.1)", border: "1px solid rgba(16, 185, 129, 0.2)", color: "#a7f3d0", padding: "2px 8px", borderRadius: "12px" }}>
              Active Session
            </span>
          ) : (
            <span style={{ fontSize: "12px", background: "rgba(234, 179, 8, 0.1)", border: "1px solid rgba(234, 179, 8, 0.25)", color: "#fde68a", padding: "2px 8px", borderRadius: "12px" }}>
              Preparing Workspace
            </span>
          )}
        </div>

        <div style={{ display: "flex", gap: "12px" }}>
          <button className="btn-secondary" onClick={() => setShowConsole(!showConsole)}>
            {showConsole ? "Hide Terminal" : "Show Terminal"}
          </button>
          {/* Same gate as the iframe: opening the preview before Vite is up just
              shows the user a 502 page. */}
          <button className="btn-secondary" disabled={workspaceState !== "ready"} onClick={() => window.open(previewUrl, "_blank")}>
            Open Preview In New Tab
          </button>
        </div>
      </header>

      <div className="editor-layout">
        {/* Left Panel: Chat & History */}
        <div className="chat-panel">
          <div className="chat-history">
            {messages.length === 0 && (
              <div style={{ padding: "24px", color: "var(--text-muted)", fontSize: "14px", textAlign: "center", marginTop: "40px" }}>
                <p style={{ fontWeight: 600, color: "var(--text-main)", marginBottom: "8px" }}>Welcome to Amiable</p>
                What would you like to build or modify in your React app? Try typing a request below.
              </div>
            )}

            {messages.map((msg) => (
              <div key={msg.id} className={`chat-message ${msg.role}`}>
                <div style={{ fontSize: "11px", opacity: 0.6, marginBottom: "4px" }}>
                  {msg.role === "user" ? "You" : "Amiable Assistant"}
                </div>
                <div style={{ whiteSpace: "pre-wrap" }}>{msg.content}</div>
              </div>
            ))}

            {sendingPrompt && agentStatus !== "idle" && (
              <div className="chat-message assistant" style={{ background: "rgba(139, 92, 246, 0.05)", border: "1px dashed rgba(139, 92, 246, 0.2)" }}>
                <div style={{ fontSize: "11px", color: "var(--primary)", fontWeight: 600, marginBottom: "4px", display: "flex", alignItems: "center", gap: "6px" }}>
                  <span className="pulse-indicator" style={{ width: "6px", height: "6px" }} />
                  {agentStatus.toUpperCase()}
                </div>
                <div style={{ color: "var(--text-muted)", fontSize: "13px" }}>
                  {agentStatusDetail || "Agent is thinking..."}
                </div>
              </div>
            )}

            <div ref={chatEndRef} />
          </div>

          {agentStatus !== "idle" && (
            <div className="chat-status">
              <span className="pulse-indicator" />
              <span>Status: {agentStatusDetail || agentStatus}</span>
            </div>
          )}

          <div className="chat-input-area">
            <form onSubmit={sendMessage}>
              <textarea
                className="chat-input"
                placeholder="Ask Amiable to make changes... (e.g. Add a clean navbar, or install react-icons and add symbols)"
                value={inputMessage}
                onChange={(e) => setInputMessage(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !e.shiftKey) {
                    e.preventDefault();
                    sendMessage(e);
                  }
                }}
              />
              <div style={{ display: "flex", justifyContent: "flex-end" }}>
                <button type="submit" className="btn-primary" disabled={sendingPrompt || !inputMessage}>
                  {sendingPrompt ? "Coding..." : "Send Request"}
                </button>
              </div>
            </form>
          </div>
        </div>

        {/* Center Panel: Code & Editor */}
        <div className="code-panel" style={{ flexDirection: showConsole ? "column" : "row" }}>
          <div style={{ display: "flex", flex: 1, overflow: "hidden" }}>
            {/* File Tree */}
            <div className="file-tree">
              <div className="file-tree-header">Workspace</div>
              {files.map((file) => (
                <div
                  key={file.path}
                  className={`file-item ${file.is_dir ? "directory" : ""} ${activeFile === file.path ? "active" : ""}`}
                  style={{ paddingLeft: `${file.path.split("/").length * 8}px` }}
                  onClick={() => !file.is_dir && selectFile(file.path)}
                >
                  {file.is_dir ? "📁" : "📄"} {file.path.split("/").pop()}
                </div>
              ))}
            </div>

            {/* Code View */}
            <div className="editor-workspace">
              <div className="editor-tabs">
                {activeFile && (
                  <div className="editor-tab active">
                    {activeFile.split("/").pop()}
                  </div>
                )}
              </div>

              <div className="editor-view">
                {activeFile ? (
                  <>
                    <div className="line-numbers">
                      {fileContent.split("\n").map((_, i) => (
                        <div key={i}>{i + 1}</div>
                      ))}
                    </div>
                    <textarea
                      className="code-textarea"
                      value={fileContent}
                      readOnly
                      placeholder="File is empty"
                    />
                  </>
                ) : (
                  <div style={{ display: "flex", alignItems: "center", justifyContent: "center", width: "100%", height: "100%", color: "var(--text-muted)", fontSize: "14px" }}>
                    Select a file from the workspace tree to view code
                  </div>
                )}
              </div>
            </div>
          </div>

          {/* Terminal Console output */}
          {showConsole && (
            <div style={{ height: "200px", background: "#0c0d10", borderTop: "1px solid var(--border-color)", display: "flex", flexDirection: "column" }}>
              <div style={{ height: "30px", background: "#12141a", display: "flex", alignItems: "center", justifyContent: "space-between", padding: "0 16px", fontSize: "11px", fontWeight: 700, color: "var(--text-muted)", textTransform: "uppercase" }}>
                <span>Build & Execution Output</span>
                <button style={{ background: "transparent", border: "none", color: "var(--primary)", cursor: "pointer" }} onClick={() => setTerminalOutput("")}>
                  Clear
                </button>
              </div>
              <div style={{ flex: 1, padding: "12px", overflowY: "auto", fontFamily: "var(--font-mono)", fontSize: "12px", color: "#34d399", whiteSpace: "pre-wrap" }}>
                {terminalOutput || "Console active. Run npm run build or send prompts to see live output here...\n"}
              </div>
            </div>
          )}
        </div>

        {/* Right Panel: Live Preview */}
        <div className="preview-panel">
          <div className="preview-header">
            <span style={{ fontSize: "12px", fontWeight: 600 }}>Live Preview</span>
            <div className="preview-address-bar">{previewUrl}</div>
            {/* Disabled until the workspace is ready: there is nothing to reload,
                and a request now would just 502. */}
            <button className="btn-secondary" style={{ padding: "4px 8px", fontSize: "11px" }} disabled={workspaceState !== "ready"} onClick={() => {
              const iframe = document.getElementById("preview-iframe") as HTMLIFrameElement;
              if (iframe) iframe.src = iframe.src;
            }}>
              Reload
            </button>
          </div>
          <div className="preview-iframe-container">
            {/* The iframe is mounted only once the workspace is ready. Before that
                nothing is listening on the preview port, so the router answers
                502 — and an iframe never retries a failed load, so an early mount
                leaves a permanently broken preview. */}
            {session && workspaceState === "ready" ? (
              <iframe
                id="preview-iframe"
                className="preview-iframe"
                src={previewUrl}
              />
            ) : (
              <div style={{ display: "flex", flexDirection: "column", alignItems: "center", justifyContent: "center", gap: "12px", height: "100%", padding: "24px", textAlign: "center", color: "var(--text-muted)", fontSize: "14px", background: "#15171e" }}>
                {workspaceState === "failed" ? (
                  <>
                    <span style={{ color: "#fca5a5", fontWeight: 600 }}>Workspace setup failed</span>
                    <span style={{ maxWidth: "420px", wordBreak: "break-word" }}>{workspaceError}</span>
                    {/* Reissues the signed bind to the SAME sandbox, which is the
                        only thing that restarts a failed bootstrap. A page reload
                        would just resume the cached session and land back here. */}
                    <button className="btn-secondary" disabled={retrying} onClick={() => void retryWorkspace()}>
                      {retrying ? "Retrying..." : "Retry workspace setup"}
                    </button>
                  </>
                ) : session ? (
                  <>
                    <div className="pulse-indicator" style={{ width: "20px", height: "20px" }} />
                    <span>Preparing workspace, the preview will appear when it is ready...</span>
                  </>
                ) : (
                  <span>Preview offline</span>
                )}
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
