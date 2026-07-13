"use client";

import { useState, useEffect } from "react";
import { useRouter } from "next/navigation";

interface Project {
  id: string;
  title: string;
  initial_prompt: string;
  user_id: string;
  created_at: string;
}

export default function Dashboard() {
  const router = useRouter();
  const [projects, setProjects] = useState<Project[]>([]);
  const [showModal, setShowModal] = useState(false);
  const [title, setTitle] = useState("");
  const [initialPrompt, setInitialPrompt] = useState("");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [user, setUser] = useState<{ username: string } | null>(null);

  useEffect(() => {
    const token = localStorage.getItem("amiable_token");
    if (!token) {
      router.push("/");
      return;
    }

    const userData = localStorage.getItem("amiable_user");
    if (userData) {
      setUser(JSON.parse(userData));
    }

    fetchProjects(token);
  }, [router]);

  const fetchProjects = async (token: string) => {
    const apiUrl = process.env.NEXT_PUBLIC_API_URL || "http://localhost:8000";
    try {
      const response = await fetch(`${apiUrl}/api/v1/projects`, {
        headers: {
          Authorization: `Bearer ${token}`,
        },
      });

      if (!response.ok) {
        throw new Error("Failed to fetch projects");
      }

      const data = await response.json();
      setProjects(data || []);
    } catch (err: any) {
      setError(err.message || "Failed to load projects");
    }
  };

  const handleCreateProject = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!title) return;

    setLoading(true);
    setError("");

    const token = localStorage.getItem("amiable_token");
    const apiUrl = process.env.NEXT_PUBLIC_API_URL || "http://localhost:8000";

    try {
      const response = await fetch(`${apiUrl}/api/v1/projects`, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${token}`,
        },
        body: JSON.stringify({ title, initial_prompt: initialPrompt }),
      });

      const data = await response.json();

      if (!response.ok) {
        throw new Error(data.error || "Failed to create project");
      }

      // Store sandbox details in localStorage to use in the editor
      if (data.session_id && data.sandbox_id) {
        const sessionConfig = {
          sessionId: data.session_id,
          sandboxId: data.sandbox_id,
          gatewayUrl: data.gateway_url,
        };
        localStorage.setItem(`sandbox_session_${data.project.id}`, JSON.stringify(sessionConfig));
      }

      router.push(`/project/${data.project.id}`);
    } catch (err: any) {
      setError(err.message || "Failed to create project");
    } finally {
      setLoading(false);
    }
  };

  const handleLogout = () => {
    localStorage.removeItem("amiable_token");
    localStorage.removeItem("amiable_user");
    router.push("/");
  };

  const handleDeleteProject = async (e: React.MouseEvent, projectId: string) => {
    e.stopPropagation();
    
    if (!confirm("Are you sure you want to delete this project? This will permanently delete the project and terminate its active sandbox session.")) {
      return;
    }

    const token = localStorage.getItem("amiable_token");
    const apiUrl = process.env.NEXT_PUBLIC_API_URL || "http://localhost:8000";

    try {
      const response = await fetch(`${apiUrl}/api/v1/projects/${projectId}`, {
        method: "DELETE",
        headers: {
          Authorization: `Bearer ${token}`,
        },
      });

      if (!response.ok) {
        const data = await response.json();
        throw new Error(data.error || "Failed to delete project");
      }

      setProjects((prev) => prev.filter((p) => p.id !== projectId));
      localStorage.removeItem(`sandbox_session_${projectId}`);
    } catch (err: any) {
      setError(err.message || "Failed to delete project");
    }
  };

  return (
    <div className="dashboard-container">
      <header className="dashboard-header">
        <h1 className="header-title">Amiable Dashboard</h1>
        <div className="header-user-section">
          {user && <span style={{ fontSize: "14px", color: "var(--text-muted)" }}>Welcome, {user.username}</span>}
          <button className="btn-secondary" onClick={handleLogout}>Log Out</button>
        </div>
      </header>

      <main className="dashboard-main">
        <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center" }}>
          <div>
            <h2>My Projects</h2>
            <p style={{ color: "var(--text-muted)", fontSize: "14px", marginTop: "4px" }}>
              Select a project or create a new one to launch your AI development sandbox
            </p>
          </div>
          <button className="btn-primary" onClick={() => setShowModal(true)}>+ New Project</button>
        </div>

        {error && (
          <div
            style={{
              padding: "12px",
              borderRadius: "8px",
              background: "rgba(239, 68, 68, 0.1)",
              border: "1px solid rgba(239, 68, 68, 0.2)",
              color: "#fca5a5",
              marginTop: "20px",
              fontSize: "14px",
            }}
          >
            {error}
          </div>
        )}

        <div className="dashboard-grid">
          {projects.map((project) => (
            <div
              key={project.id}
              className="project-card"
              style={{ position: "relative" }}
              onClick={() => router.push(`/project/${project.id}`)}
            >
              <button
                onClick={(e) => handleDeleteProject(e, project.id)}
                style={{
                  position: "absolute",
                  top: "16px",
                  right: "16px",
                  background: "transparent",
                  border: "none",
                  color: "var(--text-muted)",
                  cursor: "pointer",
                  fontSize: "14px",
                  padding: "6px 8px",
                  borderRadius: "6px",
                  transition: "all 0.2s ease",
                  zIndex: 2,
                }}
                onMouseEnter={(e) => {
                  e.currentTarget.style.color = "#ef4444";
                  e.currentTarget.style.background = "rgba(239, 68, 68, 0.12)";
                }}
                onMouseLeave={(e) => {
                  e.currentTarget.style.color = "var(--text-muted)";
                  e.currentTarget.style.background = "transparent";
                }}
                title="Delete Project"
              >
                🗑️
              </button>
              <h3 className="project-card-title" style={{ paddingRight: "32px" }}>{project.title}</h3>
              <p style={{ color: "var(--text-muted)", fontSize: "13px", height: "40px", overflow: "hidden", textOverflow: "ellipsis", display: "-webkit-box", WebkitLineClamp: 2, WebkitBoxOrient: "vertical", marginBottom: "12px" }}>
                {project.initial_prompt || "No description / initial prompt."}
              </p>
              <div className="project-card-date">
                Created: {new Date(project.created_at).toLocaleDateString()}
              </div>
            </div>
          ))}

          {projects.length === 0 && !loading && (
            <div style={{ gridColumn: "1/-1", textAlign: "center", padding: "60px", background: "var(--bg-card)", border: "1px dashed var(--border-color)", borderRadius: "12px", color: "var(--text-muted)" }}>
              No projects created yet. Click "+ New Project" to scaffold your first application!
            </div>
          )}
        </div>
      </main>

      {showModal && (
        <div className="modal-overlay" onClick={() => setShowModal(false)}>
          <div className="modal-content" onClick={(e) => e.stopPropagation()}>
            <h2 className="modal-title">Create New Project</h2>
            <form onSubmit={handleCreateProject}>
              <div className="form-group">
                <label className="form-label" htmlFor="project-title-input">Project Title</label>
                <input
                  id="project-title-input"
                  type="text"
                  className="form-input"
                  placeholder="e.g. Portfolio Website"
                  value={title}
                  onChange={(e) => setTitle(e.target.value)}
                  required
                />
              </div>

              <div className="form-group">
                <label className="form-label" htmlFor="project-prompt-input">Initial Prompt / Description</label>
                <textarea
                  id="project-prompt-input"
                  className="form-input"
                  style={{ height: "120px", resize: "none" }}
                  placeholder="What would you like the AI to build? (e.g. Build a premium dark-theme developer portfolio with responsive layout, contact form, and projects catalog)"
                  value={initialPrompt}
                  onChange={(e) => setInitialPrompt(e.target.value)}
                />
              </div>

              <div style={{ display: "flex", justifyContent: "flex-end", gap: "12px", marginTop: "24px" }}>
                <button type="button" className="btn-secondary" onClick={() => setShowModal(false)}>Cancel</button>
                <button type="submit" className="btn-primary" disabled={loading}>
                  {loading ? "Creating..." : "Scaffold Project"}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
}
